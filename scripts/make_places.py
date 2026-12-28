#!/usr/bin/env python3
"""Make the list of places that is part of the program.

    python3 scripts/make_places.py

It downloads about 220 MB from GeoNames (https://www.geonames.org, CC BY 4.0) into
a temporary folder, writes internal/placenames/places.tsv.gz and deletes the
downloads. The same files from GeoNames always give the same result.
"""

from __future__ import annotations

import gzip
import json
import math
import re
import shutil
import tempfile
import unicodedata
import urllib.request
import zipfile
from collections import Counter, defaultdict
from collections.abc import Iterator
from dataclasses import dataclass
from email.utils import parsedate_to_datetime
from io import TextIOWrapper
from pathlib import Path

SOURCE = "https://download.geonames.org/export/dump/"
FILES = ("cities500.zip", "admin1CodesASCII.txt", "countryInfo.txt", "alternateNamesV2.zip")
TARGET = Path(__file__).resolve().parent.parent / "internal" / "placenames" / "places.tsv.gz"

# A search finds a place by its names in these languages too.
SEARCH_LANGUAGES = ("en", "pl")

# The name that is shown comes from the first language that GeoNames has for a
# country. These are the parts of countries where people speak another one.
REGION_LANGUAGES = {
    "BE.BRU": "fr",
    "BE.WAL": "fr",
    "CH.FR": "fr",
    "CH.GE": "fr",
    "CH.JU": "fr",
    "CH.NE": "fr",
    "CH.TI": "it",
    "CH.VD": "fr",
    "CH.VS": "fr",
}

# Words that say what kind of region it is. A label does without: "Mazowieckie".
REGION_WORDS = {"PL": re.compile("woj(ewództwo|\\.) ", re.IGNORECASE)}

# Districts, and places that are historical, abandoned or destroyed.
NOT_A_PLACE = {"PPLX", "PPLH", "PPLCH", "PPLQ", "PPLW"}
# Districts that GeoNames lists as places, such as "Marseille 08".
NUMBERED = re.compile(r"\D \d{1,2}$")

# Which of the four administrative levels of GeoNames is the municipality.
MUNICIPALITY_LEVEL = {"BR": 2, "JP": 2, "PT": 2}  # 3 elsewhere

# Below this average size, in km2, the regions of a country are towns. The name
# of one would tell more than a rounded position, which is good to about 5 km.
SMALLEST_REGION = 500

WITHOUT_ACCENT = str.maketrans(
    {"ł": "l", "ø": "o", "đ": "d", "ð": "d", "ı": "i", "ə": "a", "ħ": "h", "ß": "ss", "æ": "ae"}
    | {"œ": "oe", "þ": "th", "-": " ", "–": " ", "’": "'", "‘": "'", "ʻ": "'", "`": "'"}
)


@dataclass(frozen=True)
class Name:
    language: str
    text: str
    preferred: bool
    short: bool
    period: bool


@dataclass
class Place:
    id: int
    name: str
    kind: str
    country: str
    region: str
    codes: tuple[str, ...] = ()
    population: int = 0
    latitude: float = 0
    longitude: float = 0


@dataclass(frozen=True)
class Country:
    area: float
    languages: tuple[str, ...]


def download(folder: Path) -> str:
    """Fetch the files and return the date of the newest one."""
    dates = []
    for name in FILES:
        with urllib.request.urlopen(SOURCE + name) as answer, (folder / name).open("wb") as file:
            shutil.copyfileobj(answer, file)
            dates.append(parsedate_to_datetime(answer.headers["Last-Modified"]).date())
    return max(dates).isoformat()


def lines(path: Path) -> Iterator[list[str]]:
    if path.suffix == ".zip":
        with zipfile.ZipFile(path) as archive, archive.open(path.stem + ".txt") as member:
            for line in TextIOWrapper(member, "utf-8"):
                yield line.rstrip("\n").split("\t")
        return
    with path.open(encoding="utf-8") as file:
        for line in file:
            if not line.startswith("#"):
                yield line.rstrip("\n").split("\t")


def read_countries(folder: Path) -> dict[str, Country]:
    countries = {}
    for row in lines(folder / "countryInfo.txt"):
        languages = row[15].split(",")
        # "en" without a country is only spoken there by many, unlike "en-ZA".
        spoken = [languages[0], *(language for language in languages[1:] if language != "en")]
        # Italian towns have German and French names on this list, such as "Rome".
        if row[0] == "IT":
            spoken = ["it"]
        countries[row[0]] = Country(
            float(row[6] or 0), tuple(language.split("-")[0] for language in spoken)
        )
    return countries


def read_regions(folder: Path, countries: dict[str, Country]) -> dict[str, Place]:
    regions = {}
    for code, name, _, number in lines(folder / "admin1CodesASCII.txt"):
        regions[code] = Place(int(number), name, "region", code.partition(".")[0], code)
    count = Counter(region.country for region in regions.values())
    return {
        code: region
        for code, region in regions.items()
        if region.country in countries
        and countries[region.country].area / count[region.country] >= SMALLEST_REGION
    }


def read_places(folder: Path) -> list[Place]:
    places = [
        Place(
            id=int(row[0]),
            name=row[1],
            kind=row[7],
            country=row[8],
            region=f"{row[8]}.{row[10]}",
            codes=tuple(row[11:14]),
            population=int(row[14]),
            latitude=float(row[4]),
            longitude=float(row[5]),
        )
        for row in lines(folder / "cities500.zip")
        if row[7] not in NOT_A_PLACE and not NUMBERED.search(row[1])
    ]
    return without_districts(places)


def without_districts(places: list[Place]) -> list[Place]:
    """Leave out the parts of a city that GeoNames lists as places of their own.

    Holborn in London is one, and Ursynów in Warsaw. A part is five times smaller
    than the city or more. It lies in the middle of the city, or further out in
    the same municipality, but not so far that it could be a separate village.
    Both distances grow with the area of a city, so with the root of its population:
    2.5 km and 9 km for a million people.
    """
    towns = defaultdict(list)
    for place in places:
        towns[place.region].append(place)
    parts = set()
    for city in places:
        if city.population < 100_000:
            continue
        size = math.sqrt(city.population / 1_000_000)
        for place in towns[city.region]:
            if place.population * 5 > city.population or place.kind == "PPLC":
                continue
            if distance(city, place) < size * (9 if same_municipality(city, place) else 2.5):
                parts.add(place.id)
    return [place for place in places if place.id not in parts]


def same_municipality(city: Place, place: Place) -> bool:
    level = MUNICIPALITY_LEVEL.get(city.country, 3)
    codes = zip(city.codes, place.codes, strict=True)
    return city.codes[level - 2] != "" and all(one in ("", other) for one, other in codes)


def distance(one: Place, other: Place) -> float:
    """Kilometres between two places that are close to each other."""
    north = other.latitude - one.latitude
    east = (other.longitude - one.longitude) * math.cos(math.radians(one.latitude))
    return math.hypot(north, east) * 111.2


def read_names(folder: Path, wanted: set[int]) -> tuple[dict[int, list[Name]], set[str]]:
    """Return the names of the wanted places, and the languages with Latin letters."""
    names = defaultdict(list)
    count: Counter[str] = Counter()
    latin: Counter[str] = Counter()
    for row in lines(folder / "alternateNamesV2.zip"):
        language = row[2].partition("-")[0]
        # Longer codes are postal codes, airports, links and the like.
        if not 2 <= len(language) <= 3 or int(row[1]) not in wanted:
            continue
        preferred, short, colloquial, historic = (flag == "1" for flag in row[4:8])
        count[language] += 1
        latin[language] += is_latin(row[3])
        if not colloquial and not historic:
            period = any(row[8:10])
            names[int(row[1])].append(Name(language, row[3], preferred, short, period))
    return names, {language for language in count if latin[language] * 2 > count[language]}


def is_latin(text: str) -> bool:
    return all(
        character < "\u0250" or "\u1e00" <= character <= "\u1eff" or not character.isalpha()
        for character in text
    )


def plain(text: str) -> str:
    """The text in small letters without accents."""
    letters = unicodedata.normalize("NFD", text.lower())
    return "".join(c for c in letters if not unicodedata.combining(c)).translate(WITHOUT_ACCENT)


def best_name(names: list[Name], language: str, region: bool = False) -> Name | None:
    """The preferred name, without a period in which it was used, and then the shortest.

    A short name is a kind of nickname, unless it is also the preferred one, like
    "Warszawa". For a region it is the usual name: "Berlin", not "Land Berlin".
    """
    candidates = [
        name
        for name in names
        if name.language == language and (region or name.preferred or not name.short)
    ]
    return min(
        candidates,
        key=lambda name: (
            region and not name.short,
            not name.preferred,
            name.period,
            len(name.text),
            name.text,
        ),
        default=None,
    )


def local_name(
    place: Place, names: list[Name], countries: dict[str, Country], latin: set[str]
) -> str:
    """How people there call the place.

    GeoNames already has most places in the local spelling, and its other lists of
    names contain many mistakes. But it has well-known places in English: "Rome".
    So another name must be a really different one, and the name that GeoNames has
    must not be known in a language of the country.
    """
    country = countries.get(place.country)
    if country is None:
        return place.name
    region = place.kind == "region"
    language = REGION_LANGUAGES.get(place.region, country.languages[0])
    if language not in latin:
        return place.name
    if any(n.text == place.name and n.language in (language, *country.languages) for n in names):
        return place.name
    name = best_name(names, language, region)
    if name is None or not is_latin(name.text):
        return place.name
    present, new = plain(place.name), plain(name.text)
    if present in (new, new + " city"):
        return name.text if place.name.isascii() else place.name
    if present in new or (new in present and not region):
        return place.name
    if not name.preferred and not any(n.text == place.name and n.language == "en" for n in names):
        return place.name
    return name.text[0].upper() + name.text[1:]


def make(folder: Path, date: str) -> bytes:
    countries = read_countries(folder)
    regions = read_regions(folder, countries)
    places = read_places(folder)
    every = [*regions.values(), *places]
    names, latin = read_names(folder, {place.id for place in every})

    rows = [f"# Places from GeoNames, https://www.geonames.org, {date}, CC BY 4.0"]
    # Neighbours have similar numbers, so this order makes the file smaller.
    every.sort(key=lambda p: (p.kind != "region", p.country, p.region, p.latitude, p.id))
    for place in every:
        known = names.get(place.id, [])
        shown = local_name(place, known, countries, latin)
        if place.kind == "region" and (word := REGION_WORDS.get(place.country)):
            shown = word.sub("", shown, count=1)
            shown = shown[0].upper() + shown[1:]
        other = {}
        for language in SEARCH_LANGUAGES:
            name = best_name(known, language, place.kind == "region")
            text = name.text if name else place.name if language == "en" else shown
            if text != shown:
                other[language] = text
        row = [
            str(place.id),
            shown,
            json.dumps(other, ensure_ascii=False, separators=(",", ":")) if other else "",
            place.country,
        ]
        if place.kind != "region":
            region = regions.get(place.region)
            row += [
                str(region.id) if region else "",
                str(place.population),
                f"{place.latitude:.3f}",
                f"{place.longitude:.3f}",
            ]
        rows.append("\t".join(row))
    return gzip.compress(("\n".join(rows) + "\n").encode(), compresslevel=9, mtime=0)


def main() -> None:
    with tempfile.TemporaryDirectory(prefix="geonames-") as folder:
        date = download(Path(folder))
        TARGET.write_bytes(make(Path(folder), date))
    print(f"{TARGET}: {TARGET.stat().st_size:,} bytes, GeoNames of {date}")


if __name__ == "__main__":
    main()

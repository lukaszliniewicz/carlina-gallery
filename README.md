# Carlina Gallery

Carlina Gallery shows the photos that you keep in Nextcloud or in folders on your own server,
and helps you find them again: by place, by person, or by what is in the picture. Your files
stay where they are, and you need no cloud service. Everybody at home can have an account of
their own.

![The photos of a library in the order of their days, each day with its place](docs/pictures/timeline.webp)

## What it does

- **Brings everything together.** Go through your photos by date, folder, album or person, or
  on a map, and zoom in to the smallest detail. You can also upload photos to the gallery itself.
- **Finds photos by what they show.** Write “dog in the grass” or “old car”, and there they are,
  without a single tag. The model for this runs on your own machine.
- **Knows your people,** if you switch that on. Give somebody a name once, and the gallery finds
  them in other photos too. This also stays on your machine.
- **Helps you keep order.** Correct dates and places, add captions and tags, mark favourites, and
  make albums that fill themselves, for one photo or for thousands. You can take it back, and
  none of it changes your files.
- **Reads what cameras write:** JPEG, HEIC, AVIF and JPEG XL, and RAW files from Canon, Nikon,
  Sony, Fujifilm, Olympus and Panasonic as well as DNG. If a RAW file has a JPEG of full size
  in it, you see the photo as your camera showed it.
- **Leaves the decisions to you.** It moves, renames or deletes files only in folders where you
  allow it, and what you delete goes to a trash first. No photo goes to an AI service unless you
  say so.
- **Gets on with assistants.** Connect Claude, Codex, OpenCode or another one through MCP, and it
  can look for photos, tag and describe them, or name people, with only the rights you give it.

The interface is in English and Polish.

![A search for mountains in autumn, with the photos that show them first](docs/pictures/search.webp)

## If your photos are in Nextcloud

You can leave them there. Nothing has to be copied, and Nextcloud needs no extra app:

1. The administrator of the gallery enters the address of your Nextcloud.
2. Everybody signs in to their own account on the page of Nextcloud. The gallery never sees the
   password.
3. Everybody chooses the folders that they want to see in the gallery.

A photo that your phone uploads to Nextcloud appears in the gallery within about a quarter of
an hour. If you move, rename or delete a photo in the gallery, Nextcloud itself does the work. So
its shares and favourites stay, and you find what you deleted under **Deleted files** there.

If Nextcloud runs on the same server, the gallery can also read the photos straight from the
disk, which is much faster. [The instructions](docs/installation.md#photos-in-nextcloud) say more.

## Install it

You need a computer with Linux and [Docker](https://docs.docker.com/engine/install/) that stays
on, such as a home server or a Raspberry Pi, and about 5 GB of free space. Then run:

```sh
curl -L https://github.com/lukaszliniewicz/carlina-gallery/releases/latest/download/carlina-gallery.tar.gz | tar xz
cd carlina-gallery
docker compose up --detach
```

After a few minutes, open <http://localhost:8088>, or port 8088 of your server from another
computer, and create your account.
[Installing Carlina Gallery](docs/installation.md) explains how to add your photo folders, open
the gallery from other places, and update it. Read it first if the internet can reach your
machine.

### If this is new to you, ask an assistant

You do not have to know Docker. An AI assistant that can work on your computer will install the
gallery with you and explain what it does, for example Claude Code, Codex or
[OpenCode](https://opencode.ai). OpenCode is free and has free models for which you need no
account. Start it on the computer where the gallery is to run, and write:

> Install Carlina Gallery on this computer with me. The instructions are at
> https://github.com/lukaszliniewicz/carlina-gallery/blob/main/docs/installation.md
> Tell me what each step is for before you do it, and ask me where my photos are.

Create your account in the browser yourself, and do not tell the assistant your passwords. Some
free models learn from what people write to them.

Once the gallery runs, an assistant can
[go through the settings with you](docs/installation.md#let-an-assistant-set-it-up), too.

## Good to know

- **The gallery is new, so please keep a backup of your photos,** as you should with any program
  that looks after them.
- It does not show videos yet. Next I want it to bring along tags, albums and captions from
  other programs, first from XMP files, then from Google Photos and Lightroom. Videos come after
  that.
- You can choose [another model for the search](docs/search-models.md), or
  [a model that describes your photos](docs/description-models.md), at home or from a provider.
  I have [compared the search models](docs/search-model-comparison.md) on 3,600 photos.
- Choose a photo and look under "More" for **Similar photos**. The details of an opened photo have
  the same link.
- With a graphics card in any computer at home, a second model can
  [look more closely at the best results](docs/second-look.md) of a search.

## How it is built

- **One compiled program,** written in Go, answers the browser, looks through your folders and
  makes the previews. Next to it runs only a PostgreSQL database, which is not connected to any
  network.
- **Made for large collections.** Every change is tested in an invented library of 100,000 photos,
  and does not pass if a page has to read too much of the database.
- **Careful with every photo.** Each one is opened in a separate process without a network, and
  with limits on time and memory. On most current Linux systems, this process cannot see your
  other files either.
- **No graphics card needed.** The models for faces and for the search run on an ordinary
  processor.
- **The interface** is made with SvelteKit. It comes from your own server and works on phones, too.

[CONTRIBUTING.md](CONTRIBUTING.md) says which part of the code does what.

## Questions, ideas and contributions

If something does not work or is hard to understand, please
[open an issue](https://github.com/lukaszliniewicz/carlina-gallery/issues). You do not have to be a
programmer for that. [CONTRIBUTING.md](CONTRIBUTING.md) also explains how to work on the code, and
[SECURITY.md](SECURITY.md) how to report a vulnerability.

## Licences

Carlina Gallery is under the [MIT licence](LICENSE). The licences of what it brings along
are in the folder `/usr/local/share/licences` of the image, those of the Debian packages in
`/usr/share/doc`, and those of the web interface at `/licences.md` of your gallery.

The names of places come from [GeoNames](https://www.geonames.org) under
[CC BY 4.0](https://creativecommons.org/licenses/by/4.0/). I left out districts, put
well-known places into the local spelling and rounded the positions. The list is part
of the program, so where your photos were taken never leaves your server.

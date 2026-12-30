# Carlina Gallery

Carlina Gallery is a photo manager for your own server. It catalogues the photos
you already keep in Nextcloud or in a folder, without moving or changing them,
and it can also store photos you upload to it. Camera RAW, HEIC, AVIF and JPEG XL
files work next to JPEG, and you can search by what a photo shows.

**It is new, so please keep a backup of your photos,** as you should with any program that
looks after them. The gallery changes your files only where you allow it, and deletes one
for good only when you ask it to.

## What you can do with it

- Browse by timeline, folder, album, person or place on a map, and zoom into full-size
  photos.
- Correct dates, places and captions, add tags, mark favourites, and build albums that fill
  themselves. This works for one photo or for thousands, and you can take it back.
  Corrections are kept apart from the originals.
- Upload, rename and move photos and folders, and use a trash, in the folders where you allow
  that. In Nextcloud, shares and favourites stay with the files.
- Let the gallery find faces and sort them into people whom you name. It is off until you
  switch it on, and the photos stay on your machine. If its makers' terms suit you, you can
  choose a stronger model that is much better at recognising people over many years.
- Search by what a photo shows, with a model that also runs on your own machine.
- Let an AI model of your choice write captions and tags, either at home or from a provider.
  No photo goes to a provider before you have allowed it.
- Connect an assistant through MCP. It can help you with the set-up, find photos, tag and
  describe a whole library, and name people, with only the rights that you give it.
- Give several people their own accounts, and access to the libraries you choose. The
  interface is in English and Polish.

## What I am working on

1. Bringing along tags, albums and captions from other programs: XMP files first, then Google
   Photos and Lightroom.
2. Videos.

## Try it

With Docker on a Linux machine:

```sh
curl -L https://github.com/lukaszliniewicz/carlina-gallery/releases/latest/download/carlina-gallery.tar.gz | tar xz
cd carlina-gallery
docker compose up --detach
```

After a few minutes, open <http://localhost:8088> and create your account.
[Installing Carlina Gallery](docs/installation.md) explains how to add your photo
folders, set up HTTPS and update. Read it first if the internet can reach your
machine.

Two more pages are about [search by meaning](docs/search-models.md) and about
[models that describe photos](docs/description-models.md).

## Data

The names of places come from [GeoNames](https://www.geonames.org) under
[CC BY 4.0](https://creativecommons.org/licenses/by/4.0/). I left out districts, put
well-known places into the local spelling and rounded the positions. The list is part
of the program, so where your photos were taken never leaves your server.

## Contributing

Bug reports, ideas and pull requests are welcome.
[CONTRIBUTING.md](CONTRIBUTING.md) explains the code and the checks, and
[SECURITY.md](SECURITY.md) how to report a vulnerability.

Carlina Gallery is under the [MIT licence](LICENSE). The licences of what it brings along
are in the folder `/usr/local/share/licences` of the image, those of the Debian packages in
`/usr/share/doc`, and those of the web interface at `/licences.md` of your gallery.

# Carlina Gallery

Carlina Gallery is a photo manager for your own server. It catalogues the photos
you already keep in Nextcloud or in a folder, without moving or changing them,
and it can also store photos you upload to it. Camera RAW, HEIC, AVIF and JPEG XL
files work next to JPEG, and you can search by what a photo shows.

**It is still in development, so please don't trust it with your photos yet.**
There is no release, and an update can require a new, empty database.

## What you can do with it

- Browse by timeline, folder, album or place on a map, and zoom into full-size
  photos.
- Correct dates, add tags, mark favourites, and build smart albums from filters.
  Corrections are kept apart from the originals.
- Move photos to the trash and restore them.
- Give several people their own accounts and access to the libraries you choose.
- Optionally, search by meaning with a model that runs on your own machine, and
  let an AI model of your choice describe and tag photos.

## What I am working on

1. Simpler settings pages.
2. Imports that skip a broken file and carry on, and quick rescans.
3. Speed with libraries of well over 100,000 photos.
4. An easier interface for everyday use, on a phone too.
5. An MCP server through which an assistant can do whatever the web interface
   can, including tagging a whole library.

## Try it

With Docker on a Linux machine:

```sh
git clone https://github.com/lukaszliniewicz/carlina-gallery.git
cd carlina-gallery
docker compose up --build --detach
```

After a few minutes, open <http://localhost:8088> and create your account.
[Installing Carlina Gallery](docs/installation.md) explains how to add your photo
folders, set up HTTPS and update. Read it first if the internet can reach your
machine.

## Contributing

Bug reports, ideas and pull requests are welcome.
[CONTRIBUTING.md](CONTRIBUTING.md) explains the code and the checks, and
[SECURITY.md](SECURITY.md) how to report a vulnerability.

Carlina Gallery is under the [MIT licence](LICENSE).

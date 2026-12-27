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

1. Installation with Docker Compose, and simpler settings pages.
2. Imports that skip a broken file and carry on, and quick rescans.
3. Speed with libraries of well over 100,000 photos.
4. An easier interface for everyday use, on a phone too.
5. An MCP server through which an assistant can do whatever the web interface
   can, including tagging a whole library.

## Try it

You need Linux on amd64 with Docker Engine and Compose, Python 3.12, and the Go
and Node versions named in `.go-version` and `.nvmrc`.

```sh
make dev-up      # build and start; the first build takes several minutes
make dev-seed    # add twelve generated pictures
```

Open <http://127.0.0.1:8088> and sign in as `dev.admin`. The password is in
`var/dev/secrets/admin.password`. `make dev-stop` stops the app, and
`make dev-reset` deletes its database and pictures and starts again.

## Contributing

Bug reports, ideas and pull requests are welcome.
[CONTRIBUTING.md](CONTRIBUTING.md) explains the code and the checks, and
[SECURITY.md](SECURITY.md) how to report a vulnerability.

Carlina Gallery is under the [MIT licence](LICENSE).

# Contributing to Carlina Gallery

Bug reports and ideas are welcome as
[issues](https://github.com/lukaszliniewicz/carlina-gallery/issues), and so are
pull requests. For anything larger than a fix, please open an issue first, so that
we can agree on the shape before you spend an evening on it. Report
vulnerabilities [privately](SECURITY.md).

What you contribute will be under the [MIT licence](LICENSE), like the rest.

## How it is built

One Go program, `galleryd`, serves the web interface and the API, and runs the
background workers. The web interface is a static SvelteKit app. PostgreSQL, with
pgvector and PostGIS, holds the catalogue and the job queue.

| Folder | What is in it |
|---|---|
| `cmd/galleryd` | The commands: API server, workers, migrations, checks |
| `internal/api` | HTTP routes. `rights.go` says what a program may do with each of them |
| `internal/source`, `internal/nextcloud` | Finding and reading photos in folders and in Nextcloud |
| `internal/catalog` | Photos and their versions |
| `internal/photos`, `internal/photolist` | The list of all photos, and the part of it that a person sees: timeline, folders, filters |
| `internal/photochanges`, `internal/albums` | Everything that people change about photos, with the way back, and albums |
| `internal/changelog` | What programs have changed in somebody's name, and how to take it back |
| `internal/workers`, `internal/media` | Background jobs, reading metadata, making previews, finding faces and telling them apart, sending photos to AI services |
| `internal/previews`, `internal/faces` | Which photos have their previews, which were searched for faces, the vectors of these faces, and which files can go |
| `internal/people` | Whose these faces are: the job that sorts them, what somebody says about them, and the way back |
| `internal/search`, `internal/providers` | Search by meaning, and the AI services it can use |
| `internal/searchmodel` | The model for it that the gallery runs itself. `uv run scripts/make_search_model.py` makes its files, and needs [uv](https://docs.astral.sh/uv/) |
| `internal/consents` | Which photos an AI service outside the house may have |
| `internal/queue`, `internal/descriptions` | The queue of photos that AI models describe, and what they have seen |
| `internal/placenames` | The list of places and where a photo was taken. `python3 scripts/make_places.py` makes a new list |
| `internal/identity` | Accounts, sessions, libraries and their members |
| `db/migrations` | The database schema |
| `web` | The web interface |
| `dev` | The development environment and the browser checks |

## Set up and run

You need Linux on amd64 with Docker Engine and Compose, Python 3.12, and the Go
and Node versions named in `.go-version` and `.nvmrc`. Windows and macOS are fine
for working on the web interface and its tests.

`make dev-up` builds and starts everything in containers that belong to your
checkout, and `make dev-seed` adds a few generated pictures. Others wait in
`var/dev/photos`, which is a folder of the server in the settings. The gallery can change what
is in `var/dev/photos/Garden` if you allow it. With
`make dev-seed PHOTOS=100000`, a whole invented library follows, with folders, dates,
places, tags, albums and people. It never reads your own settings, photos or Nextcloud account.
Open <http://127.0.0.1:8088> and sign in as `dev.admin` with the password in
`var/dev/secrets/admin.password`. If the port is taken, choose another the first time:
`python3 scripts/dev.py up --port 8188`.

After a change to the web interface, run `make dev-web` and reload the page. After
a change to Go code, run `make dev-up` again. `make dev-stop` stops everything, and
`make dev-reset` deletes the development database and pictures and starts again.

`make images` builds the gallery as people get it, and
`GALLERY_VERSION=dev docker compose up --detach` starts it.

## Check a change

```sh
npm --prefix web ci
python3 -m venv var/checks && var/checks/bin/pip install -r scripts/requirements-checks.lock

make check PYTHON=var/checks/bin/python   # format, analysis, and tests without a database
make test-db                              # all Go tests, with a throwaway database in Docker
make dev-smoke                            # everyday tasks in a real browser; needs a running dev-up
```

While you work, `scripts/test-db.sh -run Album ./internal/albums` runs a few
database tests, and `cd web && npx vitest` those of the web interface.

`scripts/test-db.sh -tags=scale -v ./internal/testlibrary` fills a gallery with 100,000
photos and counts how much of the database everyday requests read. It takes a minute or
two, so only GitHub runs it for every change. A new list belongs there.

## Pull requests

- Keep each one to a single change. CodeRabbit reviews them, and it reads at most
  100 files at a time.
- A fix starts with a test that fails without it.
- Test what a person or a caller sees. A test that compares source text breaks with
  every edit and proves little.
- Say what you checked, and what you could not check.
- Use only generated or freely licensed pictures in tests.

[AGENTS.md](AGENTS.md) lists the rules that keep photos and private data safe. They
apply to people as well.

## A release

A tag such as `v1.2.3` on `main` builds and publishes the images. It also prepares the
release on GitHub as a draft, with the archive that people download. I write there what is new,
and whether `compose.yaml` or the scripts have changed, and publish it as the latest one. The
releases with the search model must never be the latest.

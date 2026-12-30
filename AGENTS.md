# Working on Carlina Gallery with a coding agent

[CONTRIBUTING.md](CONTRIBUTING.md) explains the code, the setup and the checks.
These rules are for whoever, or whatever, changes code or runs commands here.

## Things you must not touch

- Never point a test, a migration or a Compose command at a database, a photo
  folder or a Nextcloud account that holds somebody's data. `make dev-up` and
  `make test-db` create their own.
- Before you delete something, find out who it belongs to. Remove containers,
  volumes and folders by their exact name.
- Never write a password, key, token or database address into the repository, a
  command line, a log or a commit message.

## Rules for the code

- Originals are never changed. Deleting one for good needs a deliberate
  confirmation, and an uncertain answer from a server is checked again before
  anything is called deleted.
- Talk to Nextcloud only through Login Flow v2, OCS and WebDAV, never through its
  database or configuration.
- Change files in a mounted folder only if an administrator has allowed it for that
  folder, and only through the open folder. It can be one of Nextcloud's, and the
  page says before what that means there.
- Every request checks the person's current session, and every query their library
  membership and access to the source. A write checks all three in its own
  transaction. Results of old jobs must not overwrite newer ones, which is what the
  generations, leases and revision checks are for.
- Take locks in the same order as the existing code. A change to a transaction or
  to its order needs a test against PostgreSQL.
- Error messages, logs and API answers contain no secrets, file paths, private
  coordinates, job contents or replies from AI services. Whoever may see a
  photo may also know its folder inside the source, but not where the source is on the
  server.
- Photos and their details go to an outside service only after an owner or manager of
  the library has allowed it, and those from somebody's Nextcloud only after that
  person has.
- Image decoding runs in a separate process with limits on time, memory and
  threads. `launch` in `internal/media` starts it without a network and with no files
  but those of the photo.
- Lists are read in pages. No request may load a whole library into memory. A scan
  holds one folder of a source at a time, because only a whole folder shows what is
  missing in it.
- An applied migration does not change. Add a new one.

## Style

- British English in texts, comments and commit messages, in plain words. The
  person reading the interface does not know the code.
- Small commits, each of which works. The message says what changes for the person
  using the app, or for the next developer.
- Keep analysis output, pictures from test runs and notes out of Git. `var/` is
  ignored and meant for them.

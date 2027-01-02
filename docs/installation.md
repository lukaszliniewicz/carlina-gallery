# Installing Carlina Gallery

You need a Linux server or PC with Docker Engine 25 or newer and Compose, and about
5 GB of free space besides the photos. It runs on ordinary computers (amd64) and on 64-bit
ARM, such as a Raspberry Pi. I test it on the former.

## Start it

```sh
curl -L https://github.com/lukaszliniewicz/carlina-gallery/releases/latest/download/carlina-gallery.tar.gz | tar xz
cd carlina-gallery
docker compose up --detach
```

This makes the folder `carlina-gallery` with the file for Compose and the scripts for
backups, and downloads the programs. After a few minutes, open <http://localhost:8088>, or
the same port on a server in your home, and create your account. The gallery then asks
where your photos are, how they should look and what else it should do.

Create it right away: whoever opens a new gallery first becomes its administrator. An
hour after the start that is no longer possible. `docker compose restart gallery` then
gives you another hour.

**On a server that the internet can reach**, close the port before the first start, so
that nobody is faster than you and your password does not travel unprotected:

```sh
echo "GALLERY_PORT=127.0.0.1:8088" >> .env
```

Then open the gallery through SSH. Run this on your own computer and go to
<http://localhost:8088> there:

```sh
ssh -L 8088:127.0.0.1:8088 you@your-server
```

## Add your photo folders

The gallery sees only the folders you give it, and with `:ro` at the end it can only
read them. Create `compose.override.yaml` next to `compose.yaml`, as below. The setup also
writes it for you, under **In a folder on this server**.

```yaml
services:
  gallery:
    volumes:
      - /home/me/Pictures:/photos/Pictures:ro
      - /mnt/archive/scans:/photos/Scans:ro
```

Run `docker compose up --detach` again. You can now add them in the setup, or later under
**Folders with photos** in the settings, and leave out parts of them there under **Choose folders**: single folders,
everything with a certain name, or with patterns and regular expressions under **Advanced**.

For drives that you plug in now and then, give the gallery the folder in which they
appear, with `rslave` at the end, as in `- /media/me:/photos/Drives:ro,rslave`.
Without that word the gallery notices a drive only after a restart. While a drive is
away, its photos stay in the gallery, but their originals cannot be opened.

The gallery reads them as user 1000. If it may not read a folder, add
`user: "1001:1001"` with the owner's numbers to the same file, and give the
gallery's own data to that user:

```sh
docker compose run --rm --no-deps --user 0:0 --cap-add CHOWN --cap-add DAC_READ_SEARCH \
  --entrypoint chown gallery --recursive 1001:1001 /data
```

If you add, change, move or delete photos in these folders with other programs, the gallery
shows that within a few seconds. In a library with 100,000 photos, it can take half a minute
if there was another change just before.

On network drives and in the folders of Docker Desktop on Windows and macOS, the gallery
does not hear of changes. It looks for them every ten seconds there, or less often if that
takes long. The settings say which of the two applies to a folder. If the gallery has to look
although the folder is on a disk of the server, there are more folders in it than Linux lets
a program watch. This allows more of them:

```sh
echo fs.inotify.max_user_watches=524288 | sudo tee /etc/sysctl.d/90-gallery.conf
sudo sysctl --system
```

### Folders that the gallery may change

If the gallery is to put new photos into a folder, and to move, rename and delete photos
and folders there, leave out `:ro` for that folder, as in
`- /home/me/Pictures:/photos/Pictures`, and run `docker compose up --detach`. An
administrator can then allow it for the folder in the settings. The gallery first tries
whether it can write, rename and delete there, and until somebody allows it, it only
reads. If you remove the folder from its library and add it again, somebody has to allow
it again. New files belong to the user that the gallery runs as.

Two libraries can have the same folder, or one a folder inside that of the other. A photo
that somebody deletes in one of them is then gone from both. If it moves within both
folders, it keeps its albums and tags in both. If it leaves one of them, it is gone there
until it comes back. The settings show which other libraries have a folder. The folder that
one of them has as a whole keeps its name and place.

A photo that moves or gets another name takes along what belongs to it: a RAW file its
JPEG or HEIC with the same name and the other way round, the `.xmp` and `.aae` files of
other programs, and the film of a Live Photo. If one of them cannot go, the others go back.
Only one whose old name is taken by then stays in the new place.

Deleted photos go into the hidden folder `.carlina-trash` at the top of the folder that
you have added. They keep their folders and names there, with a number if a name is taken.
So you can take them out by hand, and the gallery notices. A file is deleted for good only
if the owner of the gallery asks for that, thirty days later at the earliest. Until then
it needs its space.

Before that, the gallery compares the content. If something else is in the place of the
photo by then, for example because you have edited it in the trash, nothing is deleted and
the photo stays in the trash. Move or delete that file by hand, and then try again.

A folder goes to the trash with everything in it. The gallery first says how many of the
files are not photos, and never deletes those for good. Once nobody needs them any more,
delete them in `.carlina-trash` by hand.

Some network drives cannot rename a file without the risk of replacing another one. The
gallery refuses to change those.

### A folder that Nextcloud shows too

You can also allow it for a folder that Nextcloud shows, as external storage or because
it keeps its files there. That has a price: a photo that was moved is a new file for
Nextcloud, without its shares and favourites, and what you delete in the gallery is not in
the trash of Nextcloud. If you connect your Nextcloud account to the gallery instead, you
avoid both.

Nextcloud does not notice changes on the disk by itself. So connect your account and choose
in the settings of the folder where it is in Nextcloud. After each change, the gallery
then asks Nextcloud for the places concerned, and Nextcloud looks at them. Its apps get the
change soon after that. The gallery waits until nothing has changed for three seconds, or
half a minute if you change one photo after another. If Nextcloud does not answer, it tries
again for a day.

New files appear in any case. Whether old names go away depends on how Nextcloud has the
folder:

- **External storage:** open the options of the storage and set **Check for changes** to
  **Once every direct access**.
- **The data folder of Nextcloud:** Nextcloud goes on showing files that are gone until
  somebody runs `occ files:scan` for the person.

The settings of the folder say when this is so, and when Nextcloud last heard of a change.

### From Nextcloud to the disk

If you have added a folder from Nextcloud and its files are on this server, the gallery can
read them from the disk instead. That is much faster. The photos keep their albums, tags,
favourites, captions and people. That would not be so if you removed the folder and added it
again. There are two ways:

- **Through Nextcloud:** the gallery only reads from the disk. It still asks Nextcloud what has
  changed, and lets it rename, move and delete files, so shares, favourites and the trash of
  Nextcloud go on working. What is missing or different on the disk still comes from Nextcloud,
  such as encrypted files. You can switch back at any time.
- **On the disk:** the gallery no longer needs Nextcloud for this folder. It shows changes within
  seconds, also while Nextcloud is off. There is no way back.

1. Enter the folder in `compose.override.yaml` as above. A person's files are in
   `data/NAME/files` in the data folder of Nextcloud, and external storage is where it is
   mounted.
2. In the settings of the folder in the gallery, open **What the gallery may do here** and
   choose **Read it from the disk**. This is for an administrator who manages the library. Only
   the person whose Nextcloud account the folder comes from can choose the second way.
3. Choose the folder. The gallery compares up to a thousand files and asks for the way before it
   does anything. If more than one in a hundred is missing or different, it takes the folder for
   another one and changes nothing. So a folder with many encrypted files has to stay as it is.
   For the second way, photos from this folder must not be in the trash.

The second way takes about a minute for 100,000 photos. Afterwards the gallery goes through the
folder once and only looks at first. If you let it change files again, it tells Nextcloud of each
change, as described above.

### Tell other programs about changes

An administrator can enter an address under **Settings → Webhook**. After the gallery has
changed files in a folder on this server, it sends their names there, for example to a
backup or a media server. When you save the address, it gets a message with an empty list,
so that you see whether it works. A message looks like this:

```json
{
  "changes": [
    {
      "folder": "Pictures",
      "from": "/2024/beach.jpg",
      "to": "/2024/sea.jpg",
      "is_folder": false,
      "changed_at": "2026-12-28T15:36:12.5Z"
    }
  ]
}
```

- `folder` is the name of the folder that you gave the gallery, such as `Pictures` in the
  example above, and the paths begin there.
- `from` is missing for something new, and `to` for something that is gone for good. What
  is in the trash of the gallery has a path in `.carlina-trash`.
- A folder that was moved is one change. The files in it are not listed.
- There are at most 100 changes in a message, the oldest first. A message can come twice.

The gallery signs each message with the secret from the settings, so that nobody else can
send one. The header has the time in seconds since 1970 and the signature:

```
Carlina-Signature: t=1798472175,v1=SIGNATURE
```

The signature is the HMAC-SHA256 of the time, a dot and the message exactly as it arrived.
Refuse messages with another signature, and those whose time is more than a few minutes away
from yours. In Python you would check it like this:

```python
import hashlib, hmac, pathlib, time

secret = pathlib.Path("webhook-secret").read_text("utf-8").strip().encode()

def is_from_the_gallery(header: str, message: bytes) -> bool:
    signed = dict(part.split("=", 1) for part in header.split(","))
    expected = hmac.new(secret, signed["t"].encode() + b"." + message, hashlib.sha256)
    return hmac.compare_digest(signed["v1"], expected.hexdigest()) and abs(time.time() - int(signed["t"])) < 300
```

Keep the secret in a file that only this program can read. Other users of the computer can
see what is on a command line.

Any answer from 200 to 299 is a success. Otherwise the gallery tries again with growing
pauses and gives up after a day. It does not follow redirects. An address that starts with
`http://` has to be on the same computer or in your own network, because others could read
the names of your files on the way.

### Photos in Nextcloud

Photos in Nextcloud need no folder. An administrator enters the address of the server
in the settings, and then everybody connects their own account. The address takes
effect at once.

In their own Nextcloud, people can make, rename, move and delete folders from the gallery,
and move and rename photos, as far as Nextcloud lets them. Nobody else can, also not the
owners of the library. The files keep their shares and favourites there, and what
belongs to a photo goes along as described above. A deleted folder is in **Deleted files** in
Nextcloud, for as long as Nextcloud keeps it, and the gallery never deletes it for good.

Nextcloud takes a moment for each file, so a thousand photos need some minutes. If it does
not say what has become of one, the gallery leaves that photo alone, looks again after a
quarter of an hour, and then shows it where it is.

## Choose how the previews look

The gallery makes smaller copies of all photos, so that its pages open quickly. An
administrator chooses under **Previews** how good they look and what kind of files they are,
and can compare the choices on a photo of the gallery. The setup asks for this as well,
because the best time is before most of the copies are made, but it can be changed at any
time. The page shows what a choice means for the photos that are there. Whoever wants to
set the quality exactly finds a number for it under **Advanced**. As a rough guide, 10,000
photos need:

| | JPEG | JPEG XL |
|---|---|---|
| Smaller files | 6 GB | 5 GB |
| Balanced | 7.5 GB | 6 GB |
| Finest | 10 GB | 9 GB |
| Without the large previews | 1.5 to 2 GB | 1 to 1.5 GB |

Without the large previews, a photo takes about a second longer when somebody opens it for
the first time, and its large preview is kept from then on. Edge and the browser on Samsung
phones cannot show JPEG XL yet. The gallery converts each picture for them, which costs a
moment every time.

## Leave room for other programs

While photos come in, the gallery reads one for each processor at the same time, as far as
half of the memory goes. If that slows other programs down, an administrator can choose in
the settings for importing that it works in the background. It then takes a quarter of the
processors, and what somebody looks at still comes first. The search for faces, if you
switch it on, needs about 400 MB more than that half, and 650 MB with the stronger model.

You can also set limits for its container in `compose.override.yaml`:

```yaml
services:
  gallery:
    cpu_shares: 256
    cpus: 4
```

`cpu_shares` counts only while all processors are busy. Other containers have 1024, so each
of them then gets four times as much as the gallery. `cpus` is the most that the gallery
takes at any time, and it reads fewer photos at the same time to suit that. The same goes for
`mem_limit`, of which it takes half for reading photos, but 1 GB at least.

## Let an assistant set it up

An assistant such as Claude Code, Codex or [OpenCode](https://opencode.ai) can do most of this
with you. OpenCode is free and has free models for which you need no account. Some of them
learn from what you write, so keep passwords and private things out of it.

**Before the first account** it needs a terminal on the server. Give it this page. It can
install and start the gallery, write your photo folders into `compose.override.yaml`, and
prepare the address and HTTPS as described below. Create the account yourself, right after
the start, and keep the password to yourself.

**From then on** it works through the gallery. Connect it under **Connected programs** in the
settings with the choice **Everything**. The page shows what to enter in your program. Then
choose the prompt **Set up this gallery** there, or say:

> Set up this gallery with me.

The assistant sees what is missing and what your computer has. It asks which folders to add
and what has to stay out, such as screenshots or the pictures of a security camera, and goes
through the settings, the libraries and who may see them.

Some things stay with you, and the assistant only tells you on which page they are:
passwords and new accounts, the keys of AI services, signing in to Nextcloud, whether
photos may leave the house, and deleting for good.

**Connected programs** also lists what the assistant has changed, and you can take most of
it back there. When everything is ready, you can disconnect it, or connect it again with
fewer rights.

## Address and HTTPS

To reach the gallery from other places, put it behind a proxy that provides HTTPS.
Write its address into a file named `.env`:

```sh
GALLERY_ADDRESS=https://photos.example.com
GALLERY_PORT=127.0.0.1:8088
```

The second line keeps the port away from the network, so that only the proxy on the
same machine can use it. With [Caddy](https://caddyserver.com) the whole
configuration of the proxy is:

```
photos.example.com {
    reverse_proxy 127.0.0.1:8088
}
```

Run `docker compose up --detach` after a change to `.env`.

After many wrong passwords from one address, the gallery makes this address wait. Caddy
says by itself where a visitor comes from. Any other proxy has to do so in the header
`X-Forwarded-For`; otherwise all visitors count as one. nginx also refuses files above 1 MB
unless its configuration has `client_max_body_size 0;`.

## Update

1. Make a [backup](#back-up-and-restore), because an older version cannot read the database
   of a newer one.
2. Look under [Releases](https://github.com/lukaszliniewicz/carlina-gallery/releases) what is
   new. If it says there that `compose.yaml` or the scripts have changed, run the first line of
   [Start it](#start-it) again, in the folder above that of the gallery. Your `.env` and
   `compose.override.yaml` stay as they are.
3. In the folder of the gallery, get the new version and start it:

   ```sh
   docker compose pull
   docker compose up --detach
   ```

The database is brought up to date at the start.

To choose the version yourself, write it into `.env`. With `0.12` you get only corrections of
that version, and with `0.12.0` nothing changes until you change the number:

```sh
GALLERY_VERSION=0.12
```

## Back up and restore

```sh
scripts/backup.sh /mnt/backup/gallery
```

This copies the accounts, albums, tags and settings, the photos uploaded to the
gallery, and the previews. The gallery keeps running, and the next run with the same
folder transfers only what is new, so it suits a nightly cron job. The copy also
contains the passwords the gallery saved and the key to them, so keep it private.

It does not contain your own photo folders, `.env` or `compose.override.yaml`. It
always shows the latest state: if you want to go back further, let a backup program
such as restic or Borg keep versions of the folder.

To restore, on the same machine or a new one, download the gallery as at the start, put
`.env` and `compose.override.yaml` back, and run this in place of `docker compose up`:

```sh
scripts/restore.sh /mnt/backup/gallery
```

It refuses to touch a gallery that already has an account.

## If a password is lost

An administrator can give everybody else a new password in the settings, under
**Accounts**. For the only administrator there is a command. It asks for the new
password, and signs the account out everywhere:

```sh
docker compose exec gallery galleryd admin reset-password --username NAME
```

## If the encryption key is lost

The gallery encrypts the app passwords of connected Nextcloud accounts, the keys of
AI services and the secret of the webhook. Its own key is the file `credential.key` in the gallery's data. It
is created at the first start and is part of every backup.

Without this file, or with one from another gallery, the gallery does not start and
says so in its log. If you have a backup, put the file back from there, where it is
`data/credential.key`. If not, let the gallery forget what it can no longer read:

```sh
docker compose stop gallery
docker compose run --rm gallery forget-secrets --yes
docker compose up --detach
```

Photos, albums, tags, folders and accounts stay. Afterwards everybody connects their
Nextcloud account again in the settings, and you enter the keys of AI services and the
webhook again. The old app
passwords stay valid until you delete them in Nextcloud, under **Security** in the
personal settings. Without `--yes` the command only tells you what it would do.

## When something is wrong

`docker compose ps` shows whether both containers are healthy, and
`docker compose logs gallery` what the gallery reports.

`docker compose down` stops the gallery and keeps everything.
`docker compose down --volumes` also **deletes** the accounts, the uploaded photos
and the previews. Your own photo folders are safe in either case.

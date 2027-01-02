# Search models

Searching by what a photo shows needs an embedding model: it turns every photo and
every search text into a list of numbers, and close numbers mean a close match.

## The model of the gallery

Carlina Gallery can run such a model itself: SigLIP 2 by Google, in the size B/16. An
administrator presses **Set up this search** under **AI providers** in the settings. The
gallery then

1. tries whether the model can run on this computer,
2. fetches its two files, 384 MB, from the releases of Carlina Gallery on GitHub and
   compares their checksums,
3. looks at every photo once, the newest first, in the libraries that were chosen there.

A photo can be found as soon as the model has seen it, and new ones follow by themselves.
No photo and no search text leaves the computer.

A processor from 2013 with four cores looks at about four photos a second, so 100,000 of
them take seven hours. That needs up to 0.8 GB of memory, which is given back afterwards.
**Importing** in the settings decides how much of the computer it may use: all of the
import and the model together, or only a little in the background. The first search after
a quiet while takes about a second, the next ones a third of that, and 0.5 GB of memory
for ten minutes.

If the computer has no access to the internet, put `siglip2-pictures.onnx` and
`siglip2-texts.onnx` into the folder `models` in the data of the gallery and press the
button then. It uses what is there.

## Another model

An administrator connects one under **AI providers**. Carlina Gallery tests it with a
fixed text and two generated pictures, and saves it if it works. Up to 61 more of these
pictures show how fast it is, except at Google, where each would cost something. The page then
says how long it will need for all your photos. It can be used at once,
without a restart. Connecting a model sends no photos. That begins when the owner or a
manager of a library switches **Search by meaning** on for it. The model gets the medium
preview, never the original, its name or where it was taken.

It gets nothing until somebody has allowed it for the library: for the photos that were
uploaded to the gallery, and for each folder. This also lets the same provider describe
photos, if it can and somebody asks for it. The uploaded photos are up to the owner and
the managers of the library, folders on the server to its owner alone, and a Nextcloud to
the person whose account it is. An approval ends when the address or key of the provider
changes, or when somebody changes the folder. The library then shows that it has to be
given again. The text of a search also goes to this model while an owner or manager of
the library lets it have any of the photos, and so does the text in a smart album of that
library.

[A second model](second-look.md) can look at the best results again and put them in a better
order.

To search only in some of the photos, open the window with more choices at the right end of the
search field. It puts a text together with people, places, tags, albums, folders, cameras, a
period, stars and the kind of file.

All of it can also be typed: `person:John -camera:Xiaomi after:2020 beach`. **How search works**,
below the suggestions of the search field, has the whole list. It also tells everybody which
models search their photos, and whether these run on the computer of the gallery, in its
network or outside. A model counts as outside unless its address is certain to lead to your
own network.

The results begin with the best match. They can also be in the order of time, with the
timeline beside them. Then the page leaves out the photos that fit badly, because they would
stand between the good ones. With the model of the gallery I measured where that limit is best:
in 30 everyday searches among 3,600 photos, nine of ten right photos stayed in English and
seven of ten in Polish, and two of three that stayed were right. Nobody has measured it for
other models, so with these the page has the best 100. After a second look with d1-2B nine of
ten right photos stayed, and four of five that stayed were right. Two of the searches were for
something that no photo shows, and hardly any photo was left.

The gallery remembers what a model has made of the last texts, at most 1,000 of them and
only until it is restarted, so the model is seldom asked for the same one again. If it does not answer, the page says so instead of showing no photos.

## What can be connected

| Provider | Address | Key |
|---|---|---|
| Google Vertex AI | None | The JSON key file of a service account |
| llama.cpp, for example with Qwen3-VL-Embedding | The server | If the server asks for one |
| A server with the OpenAI interface, for example with EmbeddingGemma 2 | The server | If the server asks for one |

A model of your own is connected by the address and its name, which has to be the name
the server uses. If it has another one, the page says so.

[Which model finds photos best?](search-model-comparison.md) compares the one of the gallery
with larger ones: what they find, in English and in Polish, how fast they are, and how much
memory they need.

The address ends after the name or the port, without `/v1`. It can be the name of a
container, such as `http://llama:8080`. Plain `http://` works on the same computer, in
your own network and in a VPN such as Tailscale. Anywhere else it has to be `https://`
with a valid certificate, because photos and keys travel over it.

A server with the OpenAI interface has to accept pictures as well as text. One that
accepts text only cannot index photos. A picture is sent like this:

```json
{"input": [{"content": [{"type": "image_url", "image_url": {"url": "data:image/jpeg;base64,..."}}]}]}
```

## Changing the model

One model answers the searches of all libraries. The first one that is there does so
until an administrator chooses another under **AI providers**. The new model then gets all
photos, while search goes on with the old one, and takes over when it knows them all. Photos
that it cannot process do not hold it up, unless they are most of them. If the new model
needs an approval, every library with search has to give it first.

The numbers of the old model are kept for a week. Until then, going back takes a moment.

## What happens later

- **Another name, time limit, key or address** keeps everything that was computed, as
  long as the same model answers. Work in progress for other providers is not affected.
- **Another key or address** ends the approvals for this provider. They count again if it
  gets back the key and the address that they were given for, unless somebody has decided
  anew in the meantime.
- **A key** is stored encrypted and only ever sent to the address it was entered for.
  With another address you have to enter it again.
- **Another model behind the same name** gives other numbers. The gallery notices it at
  the next check and stops using the model. Save the provider again to accept the new
  model. It then gets all photos again.
- **Removing a provider** deletes its key, and with the model of the gallery its files.
  What the model has computed stays, and counts again when you get the same one later.
- **A photo that the model cannot process** is tried again later. After five attempts the
  section of the library counts it as failed and offers to try it at once. If the model was
  only switched off for a while, the photos follow by themselves within a few hours.

The gallery cannot tell which model a server really runs, only whether it still gives
the same answers as when it was connected.

Models that write captions and tags are a matter of their own. See
[Models that describe photos](description-models.md).

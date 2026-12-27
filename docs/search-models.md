# Search models

Searching by what a photo shows needs an embedding model: it turns every photo and
every search text into a list of numbers, and close numbers mean a close match.

An administrator connects one under **AI providers** in the settings. Carlina Gallery
tests it with a fixed text and two generated pictures, and saves it if it works. It can
be used at once, without a restart. Connecting a model sends no photos: in the library's
**Search by meaning** section you choose the model and which photos to process.

## What can be connected

| Provider | Address | Key |
|---|---|---|
| The gallery's own search service (`services/openclip`) | The computer it runs on | If you gave it one |
| Google Vertex AI, for search, descriptions and tags | None | The JSON key file of a service account |
| llama.cpp, for example with Qwen3-VL-Embedding | The server | If the server asks for one |
| A server with the OpenAI interface, for example with EmbeddingGemma 2 | The server | If the server asks for one |

A model of your own is connected by the address and its name, which has to be the name
the server uses. If it has another one, the page says so.

The address ends after the name or the port, without `/v1`. It can be the name of a
container, such as `http://openclip:8096`. Plain `http://` works on the same computer, in
your own network and in a VPN such as Tailscale. Anywhere else it has to be `https://`
with a valid certificate, because photos and keys travel over it.

A server with the OpenAI interface has to accept pictures as well as text. One that
accepts text only cannot index photos. A picture is sent like this:

```json
{"input": [{"content": [{"type": "image_url", "image_url": {"url": "data:image/jpeg;base64,..."}}]}]}
```

## What happens later

- **Another name, time limit, key or address** keeps everything that was computed, as
  long as the same model answers. Work in progress for other providers is not affected.
- **Another key or address** also stops the work in progress for this provider. If the
  photos stay on this computer, it goes on with the new settings by itself. Otherwise the
  approval was for the former address or key, so an owner of the library starts it again.
- **A key** is stored encrypted and only ever sent to the address it was entered for.
  With another address you have to enter it again.
- **Another model behind the same name** gives other numbers. The gallery notices it at
  the next check and stops using the model. Save the provider again to accept the new
  model, and process the photos again.
- **Removing a provider** deletes its key. What it has computed stays, and counts again
  when you connect the same model later.

The gallery cannot tell which model a server really runs, only whether it still gives
the same answers as when it was connected.

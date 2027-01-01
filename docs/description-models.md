# Models that describe photos

An AI model can write captions and tags for photos, read the text in them and name
landmarks. An administrator connects one under **AI providers** in the settings. It gets
no photos before somebody asks for descriptions, and before the library has allowed it.

| Provider | Address | Key |
|---|---|---|
| Google Vertex AI | None | The JSON key file of a service account |
| A service with the interface of OpenAI, for example Ollama, llama.cpp, vLLM or one that you rent | The service, with its path | If the service asks for one |

The path is most often `/v1`, as in `http://ollama:11434/v1`. The gallery adds
`/chat/completions` to it. Plain `http://` works on the same computer, in your own network
and in a VPN such as Tailscale. Anywhere else it has to be `https://`.

When you connect or check a service with the interface of OpenAI, the gallery sends its model
a red and a blue picture and asks for the colours. This also shows how the service can be made
to answer in the form that the gallery needs. It tries a JSON schema first, then any JSON
object, then plain words, and remembers what worked. A model that cannot see pictures is
refused. With Google, the gallery checks the key and the model for search. Whether the model
that describes photos works there shows with the first photo.

A model that you run or rent yourself has some more settings:

- **Photos at once.** One is right for most computers at home. A rented service can take
  more, up to 16.
- **Longest wait for an answer**, up to an hour. A computer without a graphics card can need
  many minutes for a photo. The check gives the model as long for each of its two pictures.
- **Longest answer**, 8192 tokens unless you choose another number from 256 to 65536. This
  stops a model that does not find an end. What a model thinks before its answer counts too.
  Some services refuse a question if the picture, the text and this number together are more
  than their model can hold. Take a smaller number then.
- **Extra fields** that go into every request, as a JSON object. Some models think for a long
  time before they answer, which seldom makes a description better. For many of them,
  `{"chat_template_kwargs": {"enable_thinking": false}}` switches that off. If you set
  `max_tokens` or `max_completion_tokens` here, that counts instead of the longest answer.

## With a program that you have already

A program with a model of its own can do the work as well, for example opencode, Claude Code
or Codex. The gallery needs no provider for that, and the photos go to the model of the
program. An administrator allows it for an account under **Accounts**. Its owner then connects
the program under **Connected programs** and chooses **Describe photos**. In the queue, choose
**A connected program**, and tell the program:

> Describe photos from the queue of the gallery until it is empty.

Several programs can work at the same time, and none gets the photos of another. If one
stops, its photos are free for others after half an hour, or after up to two hours if it
has asked for more time. A program with this choice sees only the photos that it is given.
It cannot search, look at others or change anything else.

## What the model gets

For each photo, the model gets a smaller copy, what the entry in the queue asks for, and the
names of the tags in the library. The date and the name of the place go with it if the entry
says so, and so do the folder and the tags from people. The library has to allow the
provider for the uploaded photos and for each folder, once for search and descriptions
together. The gallery looks at this again right before it sends a photo.

## When something goes wrong

The queue needs nobody to look after it. If the provider does not answer, refuses the key or
has reached a limit, the gallery rests for a minute, then for longer, up to half an hour, and
tries again with one photo. The page of the queue shows what is wrong. After you have changed
or checked the provider successfully, the gallery tries again at once.

If a model fails with a single photo, the gallery asks it about a plain picture. When that
works, the photo is to blame, and after three attempts it is set aside. You can let the
gallery try those again from the page of the entry.

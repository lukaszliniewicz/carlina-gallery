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

When you connect or check a model, the gallery sends it a red and a blue picture and asks
for the colours. This also shows how the service can be made to answer in the form that the
gallery needs. It tries a JSON schema first, then any JSON object, then plain words, and
remembers what worked. A model that cannot see pictures is refused.

A model that you run or rent yourself has some more settings:

- **Photos at once.** One is right for most computers at home. A rented service can take
  more, up to 16.
- **Longest wait for an answer**, up to an hour. A computer without a graphics card can need
  many minutes for a photo.
- **Extra fields** that go into every request, as a JSON object. Some models think for a long
  time before they answer, which seldom makes a description better. For many of them,
  `{"chat_template_kwargs": {"enable_thinking": false}}` switches that off. An answer has up
  to 4096 tokens, unless you set `max_tokens` or `max_completion_tokens` here.

# Search models

Searching by what a photo shows needs an embedding model: it turns every photo and
every search text into a list of numbers, and close numbers mean a close match.

Carlina Gallery can install SigLIP2 for you, which runs on an ordinary processor.
That is the one I recommend. You can also connect a model that you run yourself.
Connecting it neither downloads the model nor starts processing photos.

## Which models work

| Model | Kind of connection | Template |
|---|---|---|
| Qwen3-VL-Embedding 2B | `llama_cpp`: the `/embeddings` address of llama.cpp | [Qwen](../deploy/systemd/embedding-profile.qwen-vulkan.json.example) |
| EmbeddingGemma 2 | `openai_multimodal`: `/v1/embeddings` with images | [EmbeddingGemma 2](../deploy/systemd/embedding-profile.gemma2-vulkan.json.example) |
| Another image model | One of the two above | Start from the closest template |

Both named models have only had short tests with a small set of photos. An
OpenAI-compatible server that accepts text only cannot index photos. For
`openai_multimodal`, an image is sent like this:

```json
{"input": [{"content": [{"type": "image_url", "image_url": {"url": "data:image/jpeg;base64,..."}}]}]}
```

The model has to answer on the machine that runs Carlina Gallery, at an address such
as `http://127.0.0.1:18098`. A model on another computer can be reached through an SSH
tunnel. If the app runs in containers, the tunnel has to be open inside them.

## Connect a model

1. Start the model.
2. Copy the template and fill in what you run: the hashes of the model files, the
   llama.cpp build, the name of the model, its dimensions and the server's arguments.
   Give a different model or version a new provider and space name.
3. Let Carlina Gallery ask the running model for its test results, which it stores in
   the profile and later uses to notice a changed model:

   ```sh
   galleryd settings prepare-embedding-profile \
     --definition-file embedding-profile.json \
     --output-file prepared-embedding-profile.json
   ```

   Add `--api-key-file` with a file only you can read if the model needs a key. The key
   is not written to the result.
4. In **Provider settings**, open **Add Qwen, EmbeddingGemma 2 or another
   image-embedding model** and load the prepared file. Stage it, then validate and
   activate it.
5. In the library's **Search by meaning** section, choose the model and build an index.

Every photo has to be processed again for a new model. The current index stays in use
until the new one is ready, and photos and previews are not touched. The model's files
are yours to check: step 3 records what the running model answers and cannot tell
whether it is the model you think it is.

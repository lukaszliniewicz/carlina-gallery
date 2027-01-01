# Which model finds photos best?

To choose the [search models](search-models.md) for Carlina Gallery, I compared 16 of them on the
same photos, in English and in Polish, on a graphics card and on a processor. I also tried models
that look at the first results again. This is what I found on 1 January 2027. It may help you
choose one, here or in another program.

## In short

- **For everyday searches in English the smallest model is enough.** The one that Carlina Gallery
  runs itself, SigLIP 2 B/16, has the right photo among the first 10 in 88 of 100 searches. The
  best of all manage 90.
- **Other languages gain from a larger model, or from a translator in front of the small one.**
  In Polish the smallest finds 84, with a translator 93, and the best model 95.
- **For difficult searches in English, let a second model look at the first photos again.** Yours
  do not have to be looked at anew for that. Liquid d1-2B raises the score from 47 to 65 with the
  first 20, as much as the best large search model reaches. It needs 0.7 seconds and 3 GB on a
  graphics card. vLLM-SR d3-mini reaches 80 if it may look at the first 100, which takes about 10
  seconds. In Polish it helps, too, but there the first search has to be better as well.
- **On a graphics card with 12 GB I would choose WeMM-Embedding 9B** for the search itself. It is
  among the best in everything I tried, is free for any use, and there is a ready file for
  llama.cpp.
- **Larger is not always better.** The giant SigLIP 2 finds no more than the medium ones.

## How I tested

**Photos.** 3,600 from [Crossmodal-3600](https://google.github.io/crossmodal-3600/), made as
large as the medium preview of the gallery, 768 pixels.

**Everyday searches.** Each photo has descriptions that people wrote in English and in Polish. I
searched for each of them and counted how often the right photo was among the first 10. For
"typed in a hurry" I took the accents off the Polish ones and swapped two letters.

**Difficult searches.** I wrote 100 in English that go beyond naming things, and 50 of them in
Polish as well, five with typing mistakes on purpose: "a beach without any people", "exactly
three people", "a person carrying an animal", "one person sits while the others stand", "my
dentist would not approve", "an old banger". A large AI model that can see judged everything that
any of them put among its first 5, on mixed sheets and without knowing which model had found
what. The number says how much of the first 5 was right. If I know of fewer than 5 right photos
for a search, finding all of those counts as 100. The AI model saw 700 of the photos twice
without knowing it and came to the same verdict for 94% of them. Where it changed its mind, it
was mostly kinder the second time, so the models tested last, the decision models below, may have
a point too many.

**Similar photos.** For 48 photos at random, the same AI model looked at the 5 that each search
model finds most alike, and said which of them a person would call similar.

**What counts as a difference.** In everyday searches, less than about 1.5 points is chance. In
difficult ones it is about 5 for the 100 in English and 7 for the 50 in Polish.

## What they find

How many of 100 searches are successful, or for difficult ones, how much of the first 5 is right:

| Model | Everyday, English | Everyday, Polish | Polish, typed in a hurry | Difficult, English | Difficult, Polish | Licence |
|---|---|---|---|---|---|---|
| [SigLIP 2 B/16](https://huggingface.co/google/siglip2-base-patch16-224), the model of the gallery | 88 | 84 | 61 | 47 | 24 | Apache 2.0 |
| [SigLIP 2 L/16-256](https://huggingface.co/google/siglip2-large-patch16-256) | 87 | 90 | 72 | 46 | 19 | Apache 2.0 |
| [SigLIP 2 So400m/16-256](https://huggingface.co/google/siglip2-so400m-patch16-256) | 87 | 90 | 75 | 49 | 28 | Apache 2.0 |
| [SigLIP 2 giant/16-384](https://huggingface.co/google/siglip2-giant-opt-patch16-384) | 87 | 90 | 76 | 43 | 28 | Apache 2.0 |
| [PE-Core L/14-336](https://huggingface.co/timm/PE-Core-L-14-336) | 88 | – | – | 45 | – | Apache 2.0 |
| [PE-Core G/14-448](https://huggingface.co/timm/PE-Core-bigG-14-448) | 86 | – | – | 46 | – | Apache 2.0 |
| [TIPSv2 g/14](https://huggingface.co/google/tipsv2-g14) | 84 | – | – | 36 | – | Apache 2.0 |
| [EmbeddingGemma 2](https://huggingface.co/google/embeddinggemma-2), 70 tokens a photo | 89 | 91 | 79 | 44 | 29 | Apache 2.0 |
| [Clipstral 1B](https://huggingface.co/mistralai/Mistral-Multimodal-Embed-1B) | 87 | 92 | 83 | 45 | 27 | Apache 2.0 |
| [Jina v5.1 omni small](https://huggingface.co/jinaai/jina-embeddings-v5.1-omni-small-retrieval) | 81 | 83 | 57 | 33 | 21 | CC BY-NC 4.0 |
| [WeMM-Embedding 2B](https://huggingface.co/tencent/WeMM-Embedding-2B) | 89 | 86 | 65 | 50 | 29 | Apache 2.0 |
| [WeMM-Embedding 9B](https://huggingface.co/tencent/WeMM-Embedding-9B) | 90 | 94 | 84 | 61 | 41 | Apache 2.0 |
| [CORE-Embedding 2B](https://huggingface.co/Alibaba-NLP/core-emb-2b) | 89 | 90 | 72 | 52 | 34 | CC BY 4.0 |
| [CORE-Embedding 8B](https://huggingface.co/Alibaba-NLP/core-emb-8b) | 90 | 95 | 86 | 58 | 53 | CC BY 4.0 |
| [Qwen3-VL-Embedding 2B](https://huggingface.co/Qwen/Qwen3-VL-Embedding-2B) | 87 | 88 | 68 | 40 | 28 | Apache 2.0 |
| [Qwen3-VL-Embedding 8B](https://huggingface.co/Qwen/Qwen3-VL-Embedding-8B) | 90 | 95 | 84 | 48 | 42 | Apache 2.0 |

PE-Core and TIPSv2 only know English. WeMM-Embedding 9B with 6 bits, asked in the way in which
Carlina Gallery asks llama.cpp, found at least as much as the original in this table: 90, 94 and
85, and 63 and 48 in the difficult searches. CORE-Embedding 8B is best in Polish, but more
trouble. I had to convert it for llama.cpp myself, and it wants a sentence of its own before each
search. Without that, 58 in the difficult English searches became 52.

## Similar photos

The same numbers also find photos that look like the one you have open. The share of the first 5
that a person would call similar:

| Model | Similar |
|---|---|
| Qwen3-VL-Embedding 8B and 2B, Jina v5.1 | 65 |
| CORE-Embedding 8B, 2B | 63, 62 |
| WeMM-Embedding 9B | 61 |
| TIPSv2 g/14 | 57 |
| SigLIP 2 B/16, the model of the gallery, and L/16 | 54 |
| EmbeddingGemma 2 | 53 |
| SigLIP 2 giant, So400m | 51, 48 |
| PE-Core L, G | 49, 48 |
| Clipstral 1B | 36 |

A difference of less than about 7 points is chance. A larger SigLIP does not do this better than
the small one, and Clipstral is the one to avoid for it. In Carlina Gallery you find this under
**Similar photos** in the details of an open photo, with whichever model you use.

## How fast they are

On a graphics card with 12 GB (RTX 3060):

| Model | Runtime | Photos a second | 100,000 photos | One search | Memory |
|---|---|---|---|---|---|
| SigLIP 2 B/16 | PyTorch | 228 | 7 minutes | 4 ms | 1.0 GB |
| SigLIP 2 L/16 | PyTorch | 93 | 18 minutes | 7 ms | 2.1 GB |
| SigLIP 2 So400m | PyTorch | 72 | 23 minutes | 10 ms | 2.7 GB |
| PE-Core L | PyTorch | 48 | 35 minutes | 8 ms | 3.4 GB |
| EmbeddingGemma 2, 70 tokens a photo | llama.cpp, 8 bits | 40 | 42 minutes | 7 ms | 1.5 GB |
| Clipstral 1B | PyTorch | 20 | 1.4 hours | 10 ms | 3.1 GB |
| SigLIP 2 giant | PyTorch | 16 | 1.8 hours | 8 ms | 4.1 GB |
| Jina v5.1 | PyTorch | 10 | 2.7 hours | 31 ms | 4.3 GB |
| CORE-Embedding 2B | PyTorch | 8.7 | 3.2 hours | 25 ms | 5.8 GB |
| WeMM-Embedding 2B | llama.cpp, 8 bits | 7.9 | 3.5 hours | 13 ms | 3.8 GB |
| Qwen3-VL-Embedding 2B | llama.cpp, 8 bits | 7.9 | 3.5 hours | 15 ms | 5.8 GB |
| TIPSv2 g/14 | PyTorch | 4.9 | 5.7 hours | 11 ms | 9.1 GB |
| Qwen3-VL-Embedding 8B | llama.cpp, 6 bits | 3.1 | 9 hours | 41 ms | 10.8 GB |
| WeMM-Embedding 9B | llama.cpp, 6 bits | 3.1 | 9 hours | 45 ms | 8.8 GB |

On an RTX 4090 with PyTorch and 16 bits, Qwen3-VL-Embedding 8B and CORE-Embedding 8B look at 17
photos a second, WeMM-Embedding 9B at 15 and PE-Core G at 28. The first three need 18 to 22 GB
that way.

On a processor (Ryzen 7 3700X, 8 threads, without AVX-512 or VNNI):

| Model | Runtime | Photos a second | Memory | 100,000 photos |
|---|---|---|---|---|
| SigLIP 2 B/16 | ONNX Runtime | 15.5 | 0.6 GB | 2 hours |
| SigLIP 2 L/16 | ONNX Runtime | 3.8 | 2.0 GB | 7 hours |
| SigLIP 2 So400m | ONNX Runtime | 3.0 | 2.7 GB | 9 hours |
| EmbeddingGemma 2, 70 tokens a photo | llama.cpp, 8 bits | 1.9 | not measured | 15 hours |
| Clipstral 1B | PyTorch | 0.8 | 8.2 GB | 35 hours |
| Qwen3-VL-Embedding 2B | llama.cpp, 8 bits | 0.2 | not measured | 6 days |

OpenVINO was as fast as ONNX Runtime and took a quarter to a third more memory. A processor from
2013 with four cores is about four times as slow.

## Which runtime

The same model finds the same photos in all of them, so this is about speed and memory.
Qwen3-VL-Embedding 2B on the RTX 3060:

| Runtime | Photos a second | One search | Memory |
|---|---|---|---|
| vLLM 0.36 | 12.1 | 19 ms | all that you give it |
| PyTorch | 8.7 | 27 ms | 5.1 GB |
| llama.cpp, 8 bits | 7.9 | 15 ms | 5.8 GB |

llama.cpp is usually the quick one, and it does answer a single search first. With many photos it
falls behind because it puts one picture after another through the part of the model that sees,
even if several wait. PyTorch took 8 at once here, and vLLM gathers whatever has arrived. With
another processor beside the same card, the lead of PyTorch over llama.cpp was 50% instead of
10%.

For a photo library I would still take llama.cpp: it is one program, it starts in seconds where
vLLM needs more than a minute, and it runs the 8B models on a card with 12 GB. vLLM also refuses
the form in which Carlina Gallery sends a picture to a server with the OpenAI interface, so the
two do not work together yet.

With llama.cpp, the WeMM-Embedding 9B that I recommend starts like this. Its two files are
[here](https://huggingface.co/Xylolabs/WeMM-Embedding-9B-GGUF):

```bash
llama-server -m WeMM-Embedding-9B-Q6_K.gguf --mmproj WeMM-Embedding-9B-mmproj-F16.gguf \
  --embeddings --pooling last -ngl 99 -np 2 -c 8192 -b 4096 -ub 4096 --port 8080
```

[Search models](search-models.md#another-model) tells how to connect it to Carlina Gallery.

## Smaller files

Models for a graphics card come with 16, 8, 6 or 4 bits for each number. With 8 and 6 bits,
Qwen3-VL-Embedding and Clipstral found the same as with 16. With 4 bits they lost about one
point, in Polish typed in a hurry up to two. None was faster, so the reason to choose a smaller
file is memory: Clipstral needs 3.1 GB with 16 bits and 1.7 GB with 4.

Beware of the ready 8-bit ONNX files of SigLIP 2 for processors. They also calculate with 8 bits,
and on a processor without VNNI the right photo of 1,200 was among the first 10 for 38 in 100
Polish searches instead of 83. Carlina Gallery stores 8 bits as well, but calculates with full
precision, which finds the same as the original.

## Translate the search first

Most of these models know English better than other languages. So I put a small translator from
West Slavic languages into English,
[opus-mt-tc-big-zlw-en](https://huggingface.co/Helsinki-NLP/opus-mt-tc-big-zlw-en), in front of
SigLIP 2. The photos stay as they are, only the text of the search changes.

| Polish searches | Everyday | Typed in a hurry | Difficult |
|---|---|---|---|
| SigLIP 2 B/16 | 84 | 61 | 24 |
| SigLIP 2 B/16 with the translator | 93 | 80 | 34 |
| SigLIP 2 So400m with the translator | 94 | 83 | 39 |
| Qwen3-VL-Embedding 8B without it | 95 | 84 | 42 |
| CORE-Embedding 8B without it | 95 | 86 | 53 |

That brings the smallest model close to the largest. The translator took 0.16 seconds for a
search on the processor. It stumbles over slang: the Polish for "an old banger" became "old man".
I only tried Polish. Carlina Gallery does not do this yet.

## Let a second model look again

A search model turns each photo into numbers before anybody has searched for anything, so it
cannot know what will matter. A second one can look at the search and at a photo together and say
how well they match. It gets the first 20 photos that SigLIP 2 B/16 finds, 384 pixels large
unless the table says otherwise, and sorts them again. Nothing has to be prepared for it, and the
photos do not have to be looked at anew.

I tried ordinary models that can see and answer yes or no, rerankers, and **decision models**, a
new kind that gives the probability of an answer instead of writing a text. The speed is that of
a whole search with 20 photos on the RTX 3060, with four photos at a time in llama.cpp.

| Second model | Kind | Difficult, English | Difficult, Polish | Right photo first, everyday | One search | Memory | Licence |
|---|---|---|---|---|---|---|---|
| None | | 47 | 24 | 60 | | | |
| [vLLM-SR d3-mini](https://huggingface.co/vllm-sr/d3-mini), 4B, 4 bits | Decision | 70 | 44 | 64 | 2.1 s | 5.6 GB | Apache 2.0 |
| [Perplexity Decider Flash 1.3](https://huggingface.co/perplexity-ai/pplx-decider-flash-v1.3), 4B, 4 bits | Decision | 70 | 43 | 62 | 1.9 s | 5.7 GB | Apache 2.0 |
| [H2O Lightning](https://huggingface.co/h2oai/h2o-lightning-4b), 4B, 4 bits | Decision | 70 | 44 | 59 | 2.4 s | 5.1 GB | Apache 2.0 |
| [Cloudflare Clef Flash](https://huggingface.co/Cloudflare/clef-flash), 9B, 4 bits | Decision | 68 | 45 | 63 | 3.8 s | 8.1 GB | Apache 2.0 |
| [Liquid d1-3B](https://huggingface.co/LiquidAI/d1-3B), 8 bits | Decision | 68 | 42 | 63 | 1.4 s | 4.6 GB | LFM 1.0 |
| [Liquid d1-2B](https://huggingface.co/LiquidAI/d1-2B), 8 bits | Decision | 65 | 43 | 64 | 0.7 s | 3.1 GB | LFM 1.0 |
| [vLLM-SR d3-lite](https://huggingface.co/vllm-sr/d3-lite), 0.8B, 8 bits | Decision | 58 | 32 | 53 | 0.6 s | 2.0 GB | Apache 2.0 |
| [Liquid d1-omni-600M](https://huggingface.co/LiquidAI/d1-omni-600M), 8 bits | Decision | 37 | 18 | 7 | 0.3 s | 1.4 GB | LFM 1.0 |
| [Qwen3-VL 8B](https://huggingface.co/Qwen/Qwen3-VL-8B-Instruct), 512 pixels | Ordinary | 67 | 45 | 61 | not measured | not measured | Apache 2.0 |
| [Qwen3-VL 4B](https://huggingface.co/Qwen/Qwen3-VL-4B-Instruct), 512 pixels | Ordinary | 66 | 42 | 62 | not measured | not measured | Apache 2.0 |
| Qwen3-VL 4B, 4 bits | Ordinary | 65 | 39 | not measured | 1.7 s | 5.1 GB | Apache 2.0 |
| [Qwen3-VL-Reranker 8B](https://huggingface.co/Qwen/Qwen3-VL-Reranker-8B), 512 pixels | Reranker | 65 | 40 | 71 | not measured | not measured | Apache 2.0 |
| [CORE-Reranker 8B](https://huggingface.co/Alibaba-NLP/core-reranker-8b), 512 pixels | Reranker | 65 | 40 | 61 | not measured | not measured | CC BY 4.0 |
| [Qwen3-VL-Reranker 2B](https://huggingface.co/Qwen/Qwen3-VL-Reranker-2B), 512 pixels | Reranker | 59 | 34 | 64 | not measured | not measured | Apache 2.0 |
| [CORE-Reranker 2B](https://huggingface.co/Alibaba-NLP/core-reranker-2b), 512 pixels | Reranker | 58 | 36 | 53 | not measured | not measured | CC BY 4.0 |

Liquid d1-2B stands out. With a file of 2 GB it does as well as the ordinary model with twice the
size, in less than half the time. Together with the small SigLIP 2 it finds as much in difficult
English searches as WeMM-Embedding 9B does alone, which would first have to look at all your
photos for hours. The models with 4B are a little better again and take three times as long. In
Polish this is different. There SigLIP 2 misses so much that the second look cannot make up for
it: 43 to 45 with the first 20 photos, while CORE-Embedding 8B finds 53 alone.

Below 2B the gain shrinks, and everyday searches get worse instead of better.

I did not have everything judged that d1-omni-600M found in difficult searches, so its two
numbers there may be a little low. Its result in everyday searches needs no judgement.

LFM 1.0 lets everybody use the Liquid models, except for commercial use by companies with a
yearly revenue of 10 million dollars or more.

More photos to look at bring more, and so does a better first search:

| First search | Second look | Photos | Difficult, English | Difficult, Polish |
|---|---|---|---|---|
| SigLIP 2 B/16 | None | | 47 | 24 |
| SigLIP 2 B/16 | Liquid d1-2B | 20 | 65 | 43 |
| SigLIP 2 B/16 | Liquid d1-2B | 100, in Polish 50 | 72 | 51 |
| SigLIP 2 B/16 | vLLM-SR d3-mini | 20 | 70 | 44 |
| SigLIP 2 B/16 | vLLM-SR d3-mini | 100, in Polish 50 | 80 | 55 |
| WeMM-Embedding 9B, 6 bits | None | | 63 | 48 |
| WeMM-Embedding 9B, 6 bits | Liquid d1-2B | 20 | 74 | 64 |
| WeMM-Embedding 9B, 6 bits | vLLM-SR d3-mini | 20 | 80 | 66 |
| CORE-Embedding 8B | Qwen3-VL 8B | 20 | 75 | 68 |

Five times as many photos take five times as long, so 100 of them about 3.5 seconds with d1-2B
and 10 with d3-mini on the RTX 3060. WeMM-Embedding 9B and d1-2B with 4 bits, which finds the
same as with 8, fit on that card together and take 11 of its 12 GB.

Without a graphics card this is too slow: 20 photos took Liquid d1-2B 35 to 38 seconds on 6
threads of a Threadripper PRO 3945WX, and d3-lite 24.

Everyday searches change little. After SigLIP 2 B/16 the right photo comes first somewhat more
often with most of them, but only for the large Qwen3-VL-Reranker is that more than chance. After
WeMM-Embedding 9B it came first a little less often, 63 times in 100 instead of 66, which can be
chance as well.

llama.cpp runs the decision models, too, and answers them at `/v1/systemone`. This is the
question that I asked for each photo:

```json
{
  "state": {"search": "a beach without any people"},
  "images": ["data:image/jpeg;base64,..."],
  "questions": {"match": {"type": "noul", "instructions": "Somebody searches their photos for: \"a beach without any people\". Is this photo what they are looking for?"}}
}
```

Carlina Gallery does not do any of this yet.

## What this does not show

- The photos are public ones from the internet. Yours may be harder, with many that look alike.
- No person checked the judgements of the difficult searches one by one. You may draw the line
  for "slightly creepy" elsewhere, but it was at the same place for every model.
- Speeds are from rented computers. Compare them with each other, and expect other numbers on
  yours.
- For the second look I asked every ordinary and every decision model the same question, and did
  not search for the one that suits each of them best.

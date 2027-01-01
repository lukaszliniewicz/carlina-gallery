# A second look at search results

The model that [searches by meaning](search-models.md) has looked at every photo once and
compares numbers, which takes a moment for a whole gallery. It is good at “a dog on a
beach” and weaker at “a beach without any people”. A second model can look at the best
results again, together with the words. It knows better what fits, but needs a part of a
second for each photo.

The page with the results then offers, for example, **Best 20, 6 seconds**,
**Best 50, 15 seconds** and **Best 130, 40 seconds**. The photos stay where they are until the
model has seen them all. Then they change their places once, and one button brings the first
order back.

The button at the right end of the search field opens a window in which somebody can ask for
this before the search, and choose the model if there are several. With **Always search like
this**, Enter in the search field does the same from then on, in this browser.

[The comparison of the models](search-model-comparison.md) shows what this is worth. Later I
tried how many photos are enough, with 100 difficult searches among 3,600 photos. Of the first
ten results, 3.8 were right before. With d1-2B it was 5.2 after a look at 20, 5.9 after 50, 6.0
after 100 and 6.2 after 150. In a larger gallery more photos can be worth it.

## Which model

| Model | Size | RX 480 from 2016 | Processor from 2013 | Licence |
|---|---|---|---|---|
| [d1-2B](https://huggingface.co/LiquidAI/d1-2B-GGUF), 4 bits | 1.5 GB on the card | 4 photos a second | One photo in 4 seconds | LFM 1.0, free except for companies with a yearly revenue of 10 million dollars or more |
| [vllm-d3-mini](https://huggingface.co/ggml-org/vllm-d3-mini-GGUF), 4 bits | 4.4 GB on the card | 1.3 photos a second | Too slow | Apache 2.0 |

The graphics card does not have to be in the computer with the gallery. Any model that sees
pictures works if its server can say how likely a word is. The gallery finds out by itself
how to ask it.

## Set one up with llama.cpp

These steps are for a computer with Linux and a graphics card. Its memory is only in use
while somebody looks more closely, and for a minute after that.

1. Get [llama.cpp](https://github.com/ggml-org/llama.cpp/releases), for example the version
   for Vulkan, and from the page of the model its `.gguf` file and the one whose name begins
   with `mmproj`.
2. Write a file `models.ini`:

   ```ini
   version = 1

   [*]
   ngl = 99
   np = 2
   c = 4096

   [d1-2b]
   model = /srv/models/d1-2B-Q4_0.gguf
   mmproj = /srv/models/mmproj-d1-2B-Q8_0.gguf
   ```

   Every other model gets a part of its own. Only one of them is in the memory at a time.
3. Make a key, so that nobody else in your network can use the model:

   ```bash
   (umask 077; openssl rand -hex 32 > key)
   ```

4. Start the server at the address of this computer in your network:

   ```bash
   llama-server --models-preset models.ini --models-max 1 --sleep-idle-seconds 60 --api-key-file key --no-ui --host 192.168.1.20 --port 8331
   ```

   It loads a model when the first photo comes, and gives the memory back after a minute
   without one. To have it start with the computer, make a systemd service of this line.
   If there is a firewall, let the computer with the gallery reach the port.

With vLLM, start the model as usual. vLLM keeps it in the memory for as long as it runs.

## Connect it

An administrator opens **AI providers** in the settings, chooses **Connect a provider** and
**A model for a second look**, and enters the address (`http://192.168.1.20:8331`), the name
(`d1-2b`) and the key. The gallery sends two plain pictures to see whether the model works,
and then generated ones for some seconds to see how fast it is. **Test the speed** on the
card of the model does that again, for example after a change of the graphics card.

The speed decides how many photos the page offers. What a slow model cannot do in about 40
seconds is not offered, except for the first 20 photos. If the test gets no answers, for example
because a service takes only a few requests a minute, the model is connected, but searches offer
it only after a test that works.

The model gets two photos at once, so that the graphics card never waits for the next one.
llama-server is not faster with more, and lets the first photos wait until the last ones are
done. vLLM works on several together and can be faster with more; the number is under
**Photos at once** on the card of the model. Test the speed again after a change.

## What the model gets

Nothing, until somebody has allowed it under **Library** in the settings: the owner or a
manager for uploaded photos, the owner for folders on the server, and each person for their
own Nextcloud. Search by meaning has to be on in the library. When somebody then looks more
closely, the model gets a copy of each of these photos with at most 384 pixels on the longer
side, and the words of the search. It gets no names, dates or places. The gallery checks the
permission again before each photo. Photos that it may not have keep their places among the
others, and the page says how many they are.

What the model has answered stays in the memory of the gallery until it is restarted, so the
same search is faster the next time. Nothing of it is stored.

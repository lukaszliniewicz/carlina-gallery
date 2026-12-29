/* Turns pictures and texts into numbers for search by meaning, with SigLIP2. It opens
 * no photo and knows nothing about the gallery.
 *
 *   carlina-search pictures MODEL THREADS
 *   carlina-search texts MODEL THREADS
 *
 * The input has any number of pictures or texts. A picture is red, green and blue of
 * 224 x 224 pixels. A text is 64 numbers of 32 bits, one for each piece of a word. The
 * answer to each is one line of JSON, a list of 768 numbers. As a direction, it is the
 * nearer to that of another list, the better the two fit. Its length is 1. The program
 * ends with its input. MODEL is an ONNX file, one for pictures and one for texts.
 *
 * Pictures come by the thousand, and a text now and then. So the model for pictures is
 * as fast as it can be, with 0.8 GB of memory, and the one for texts takes 0.5 GB and
 * three times as long as it could, which is a quarter of a second. */
#include "onnx.h"

#include <math.h>

#define SIDE 224
#define COLOURS 3
#define VALUES (COLOURS * SIDE * SIDE)
#define PIECES 64
#define ANSWER 768

/* Returns 0 at the end of the input. */
static int
read_all(void *target, size_t bytes)
{
	size_t got = fread(target, 1, bytes, stdin);

	if (got == 0 && feof(stdin))
		return 0;
	if (got != bytes)
		fail("the input is incomplete");
	return 1;
}

static int
look_at_picture(struct model model, const char *const *names, OrtValue **found)
{
	static unsigned char pixels[VALUES];
	static float values[VALUES];

	if (!read_all(pixels, sizeof(pixels)))
		return 0;
	/* The model wants one colour after the other, from -1 to 1. */
	for (size_t index = 0; index < VALUES; index++)
		values[index % COLOURS * SIDE * SIDE + index / COLOURS] = (float) pixels[index] / 127.5F - 1;
	run_model(model, "pixel_values", ONNX_TENSOR_ELEMENT_DATA_TYPE_FLOAT, values, sizeof(values),
		(const int64_t[]){1, COLOURS, SIDE, SIDE}, 4, names, 1, found);
	return 1;
}

static int
read_text(struct model model, const char *const *names, OrtValue **found)
{
	int32_t pieces[PIECES];
	int64_t values[PIECES];

	if (!read_all(pieces, sizeof(pieces)))
		return 0;
	for (size_t index = 0; index < PIECES; index++)
		values[index] = pieces[index];
	run_model(model, "input_ids", ONNX_TENSOR_ELEMENT_DATA_TYPE_INT64, values, sizeof(values),
		(const int64_t[]){1, PIECES}, 2, names, 1, found);
	return 1;
}

int
main(int argc, char **argv)
{
	static const char *const names[] = {"pooler_output"};
	struct model model;
	OrtValue *found = NULL;
	int texts = argc == 4 && strcmp(argv[1], "texts") == 0;
	long threads = argc == 4 ? strtol(argv[3], NULL, 10) : 0;

	if ((!texts && !(argc == 4 && strcmp(argv[1], "pictures") == 0)) || threads < 1 || threads > 64)
		fail("usage: carlina-search pictures|texts MODEL THREADS");

	model = load_model(argv[2], (int) threads, !texts);
	while (texts ? read_text(model, names, &found) : look_at_picture(model, names, &found)) {
		float *answer = numbers_in(found, ANSWER);
		float length = 0;

		for (size_t index = 0; index < ANSWER; index++)
			length += answer[index] * answer[index];
		if (!(length > 0) || isinf(length))
			fail("the model has no answer");
		for (size_t index = 0; index < ANSWER; index++)
			answer[index] /= sqrtf(length);
		print_numbers(answer, ANSWER);
		api->ReleaseValue(found);
		found = NULL;
	}
	return EXIT_SUCCESS;
}

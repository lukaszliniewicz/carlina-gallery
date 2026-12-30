/* Looks for faces in plain pixels, and describes a face in numbers. It opens no
 * photo and knows nothing about the gallery.
 *
 *   carlina-faces find MODEL SCORE
 *   carlina-faces describe sface|arcface MODEL
 *
 * The input has any number of pictures: width and height as 32-bit integers, then
 * red, green and blue of every pixel. The answer to each is one line of JSON. The
 * program ends with its input. MODEL is an ONNX file.
 *
 * With "find" and the model YuNet, the answer is a list of places that look like a
 * face with at least the given score:
 *
 *   [[x, y, width, height, five times x and y, score], ...]
 *
 * in pixels of the picture. There are many for every face. The five points are the
 * eyes, the tip of the nose and the corners of the mouth, those on the left of
 * the picture first.
 *
 * With "describe" and SFace or a model of ArcFace, every picture shows one face, and
 * has the size and the position of eyes and mouth that the model knows. The answer is
 * a list of 128 or 512 numbers, which point in nearly the same direction for two
 * pictures of the same person. */
#define _POSIX_C_SOURCE 200809L

#include "onnx.h"

#include <math.h>

#define MAX_SIDE 4096
/* The model halves a picture up to five times. */
#define MULTIPLE 32
#define STEPS 3
#define KINDS 4
#define OUTPUTS (KINDS * STEPS)
/* For squares of 8, 16 and 32 pixels: is it a face, is it an object, the box, and
 * the five points. */
static const char *const outputs[OUTPUTS] = {
	"cls_8", "cls_16", "cls_32",
	"obj_8", "obj_16", "obj_32",
	"bbox_8", "bbox_16", "bbox_32",
	"kps_8", "kps_16", "kps_32",
};
static const size_t numbers[KINDS] = {1, 1, 4, 10};

/* The models that describe a face: what their input and their answer are called, and how
 * many numbers that has. A colour is made less by middle and then divided by range. */
static const struct describer {
	const char *name, *input, *output;
	size_t numbers;
	float middle, range;
} describers[] = {
	{"sface", "data", "fc1", 128, 0, 1},
	{"arcface", "input.1", "683", 512, 127.5F, 127.5F},
};

static void *
allocate(size_t count, size_t size)
{
	void *memory = calloc(count, size);

	if (memory == NULL)
		fail("out of memory");
	return memory;
}

static float
between_0_and_1(float value)
{
	return fminf(1, fmaxf(0, value));
}

static void
print_places(float *const *values, size_t width, size_t height, float minimum)
{
	int printed = 0;

	for (size_t step = 0; step < STEPS; step++) {
		size_t square = (size_t) 8 << step;
		size_t columns = width / square;
		size_t rows = height / square;

		for (size_t index = 0; index < rows * columns; index++) {
			const float *box = values[2 * STEPS + step] + index * numbers[2];
			const float *points = values[3 * STEPS + step] + index * numbers[3];
			float column = (float) (index % columns);
			float row = (float) (index / columns);
			float side = (float) square;
			float score = sqrtf(between_0_and_1(values[step][index]) *
				between_0_and_1(values[STEPS + step][index]));
			float box_width, box_height;

			if (!(score >= minimum))
				continue;
			box_width = expf(box[2]) * side;
			box_height = expf(box[3]) * side;
			(void) printf("%s[%.2f,%.2f,%.2f,%.2f", printed++ > 0 ? "," : "[",
				(double) ((column + box[0]) * side - box_width / 2),
				(double) ((row + box[1]) * side - box_height / 2),
				(double) box_width, (double) box_height);
			for (size_t point = 0; point < 5; point++)
				(void) printf(",%.2f,%.2f", (double) ((column + points[2 * point]) * side),
					(double) ((row + points[2 * point + 1]) * side));
			(void) printf(",%.4f]", (double) score);
		}
	}
	(void) printf("%s]", printed > 0 ? "" : "[");
	end_answer();
}

/* A picture as the models want it: one colour after the other, as floats. */
struct picture {
	size_t width, height;
	float *values;
};

/* Adds black on the right and at the bottom until the sides are multiples of the
 * given number. Returns 0 at the end of the input. */
static int
read_picture(struct picture *picture, size_t multiple, int blue_first)
{
	uint32_t size[2];
	size_t started = fread(size, 1, sizeof(size), stdin);
	size_t plane;
	unsigned char *line;

	if (started == 0 && feof(stdin))
		return 0;
	if (started != sizeof(size) || size[0] < 1 || size[0] > MAX_SIDE || size[1] < 1 || size[1] > MAX_SIDE)
		fail("the size of the picture is wrong");
	picture->width = (size[0] + multiple - 1) / multiple * multiple;
	picture->height = (size[1] + multiple - 1) / multiple * multiple;
	plane = picture->width * picture->height;

	line = allocate(size[0], 3);
	picture->values = allocate(plane, 3 * sizeof(float));
	for (size_t y = 0; y < size[1]; y++) {
		if (fread(line, 3, size[0], stdin) != size[0])
			fail("the picture is incomplete");
		for (size_t x = 0; x < size[0]; x++)
			for (size_t colour = 0; colour < 3; colour++)
				picture->values[(blue_first ? 2 - colour : colour) * plane + y * picture->width + x] = line[3 * x + colour];
	}
	free(line);
	return 1;
}

/* The caller releases what was found. */
static void
show_picture(struct model model, const struct picture *picture, const char *input,
	const char *const *names, size_t count, OrtValue **found)
{
	run_model(model, input, ONNX_TENSOR_ELEMENT_DATA_TYPE_FLOAT, picture->values,
		3 * picture->width * picture->height * sizeof(float),
		(const int64_t[]){1, 3, (int64_t) picture->height, (int64_t) picture->width}, 4, names, count, found);
}

/* Returns 0 at the end of the input, like describe_face. */
static int
find_faces(struct model model, float minimum)
{
	struct picture picture;
	OrtValue *found[OUTPUTS] = {NULL};
	float *values[OUTPUTS];

	if (!read_picture(&picture, MULTIPLE, 1))
		return 0;
	show_picture(model, &picture, "input", outputs, OUTPUTS, found);
	for (size_t index = 0; index < OUTPUTS; index++) {
		size_t square = (size_t) 8 << index % STEPS;

		values[index] = numbers_in(found[index],
			picture.width * picture.height / (square * square) * numbers[index / STEPS]);
	}
	print_places(values, picture.width, picture.height, minimum);
	for (size_t index = 0; index < OUTPUTS; index++)
		api->ReleaseValue(found[index]);
	free(picture.values);
	return 1;
}

static int
describe_face(struct model model, const struct describer *describer)
{
	struct picture picture;
	OrtValue *found = NULL;

	if (!read_picture(&picture, 1, 0))
		return 0;
	for (size_t index = 0; index < 3 * picture.width * picture.height; index++)
		picture.values[index] = (picture.values[index] - describer->middle) / describer->range;
	show_picture(model, &picture, describer->input, &describer->output, 1, &found);
	print_numbers(numbers_in(found, describer->numbers), describer->numbers);
	api->ReleaseValue(found);
	free(picture.values);
	return 1;
}

int
main(int argc, char **argv)
{
	struct model model;
	const struct describer *describer = NULL;
	int find = argc == 4 && strcmp(argv[1], "find") == 0;
	float minimum = 0;
	char *end;

	if (argc == 4 && strcmp(argv[1], "describe") == 0)
		for (size_t index = 0; index < sizeof(describers) / sizeof(*describers); index++)
			if (strcmp(argv[2], describers[index].name) == 0)
				describer = &describers[index];
	if (!find && describer == NULL)
		fail("usage: carlina-faces find MODEL SCORE, or carlina-faces describe sface|arcface MODEL");
	if (find) {
		minimum = strtof(argv[3], &end);
		if (*end != '\0' || !(minimum > 0 && minimum <= 1))
			fail("the score must be a number up to 1");
	}

	model = load_model(argv[find ? 2 : 3], 1, 0);
	while (find ? find_faces(model, minimum) : describe_face(model, describer))
		;
	return EXIT_SUCCESS;
}

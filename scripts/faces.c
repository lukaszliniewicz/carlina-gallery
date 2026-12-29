/* Looks for faces in plain pixels. It opens no photo and knows nothing about the
 * gallery.
 *
 *   carlina-faces find MODEL SCORE
 *
 * The input has any number of pictures: width and height as 32-bit integers, then
 * red, green and blue of every pixel. The answer to each is one line of JSON, a
 * list of places that look like a face with at least the given score:
 *
 *   [[x, y, width, height, five times x and y, score], ...]
 *
 * in pixels of the picture. There are many for every face. The five points are the
 * eyes, the tip of the nose and the corners of the mouth, those on the left of
 * the picture first. The program ends with its input.
 *
 * MODEL is YuNet as an ONNX file. */
#define _POSIX_C_SOURCE 200809L

#include <onnxruntime_c_api.h>

#include <math.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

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

static const OrtApi *api;

static void
check(OrtStatus *status)
{
	if (status != NULL) {
		(void) fprintf(stderr, "%s\n", api->GetErrorMessage(status));
		exit(EXIT_FAILURE);
	}
}

static void
fail(const char *message)
{
	(void) fprintf(stderr, "%s\n", message);
	exit(EXIT_FAILURE);
}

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
	(void) printf("%s]\n", printed > 0 ? "" : "[");
	if (fflush(stdout) != 0)
		fail("the answer could not be written");
}

/* Returns 0 at the end of the input. */
static int
find_faces(OrtSession *session, OrtMemoryInfo *memory, float minimum)
{
	static const char *const input_names[] = {"input"};
	uint32_t size[2];
	size_t started = fread(size, 1, sizeof(size), stdin);
	size_t width, height, padded_width, padded_height, plane;
	unsigned char *line;
	float *input;
	OrtValue *tensor = NULL;
	OrtValue *found[OUTPUTS] = {NULL};
	float *values[OUTPUTS];

	if (started == 0 && feof(stdin))
		return 0;
	if (started != sizeof(size) || size[0] < 1 || size[0] > MAX_SIDE || size[1] < 1 || size[1] > MAX_SIDE)
		fail("the size of the picture is wrong");
	width = size[0];
	height = size[1];
	padded_width = (width + MULTIPLE - 1) / MULTIPLE * MULTIPLE;
	padded_height = (height + MULTIPLE - 1) / MULTIPLE * MULTIPLE;
	plane = padded_width * padded_height;

	/* The model wants blue first, one colour after the other, and black around. */
	line = allocate(width, 3);
	input = allocate(plane, 3 * sizeof(float));
	for (size_t y = 0; y < height; y++) {
		if (fread(line, 3, width, stdin) != width)
			fail("the picture is incomplete");
		for (size_t x = 0; x < width; x++)
			for (size_t colour = 0; colour < 3; colour++)
				input[(2 - colour) * plane + y * padded_width + x] = line[3 * x + colour];
	}
	free(line);

	check(api->CreateTensorWithDataAsOrtValue(memory, input, 3 * plane * sizeof(float),
		(const int64_t[]){1, 3, (int64_t) padded_height, (int64_t) padded_width}, 4,
		ONNX_TENSOR_ELEMENT_DATA_TYPE_FLOAT, &tensor));
	check(api->Run(session, NULL, input_names, (const OrtValue *const *) &tensor, 1, outputs, OUTPUTS, found));
	for (size_t index = 0; index < OUTPUTS; index++) {
		size_t square = (size_t) 8 << index % STEPS;
		OrtTensorTypeAndShapeInfo *shape;
		size_t count;

		check(api->GetTensorTypeAndShape(found[index], &shape));
		check(api->GetTensorShapeElementCount(shape, &count));
		api->ReleaseTensorTypeAndShapeInfo(shape);
		if (count != plane / (square * square) * numbers[index / STEPS])
			fail("the model is another one");
		check(api->GetTensorMutableData(found[index], (void **) &values[index]));
	}
	print_places(values, padded_width, padded_height, minimum);

	for (size_t index = 0; index < OUTPUTS; index++)
		api->ReleaseValue(found[index]);
	api->ReleaseValue(tensor);
	free(input);
	return 1;
}

int
main(int argc, char **argv)
{
	OrtEnv *environment;
	OrtSessionOptions *options;
	OrtSession *session;
	OrtMemoryInfo *memory;
	float minimum;
	char *end;

	if (argc != 4 || strcmp(argv[1], "find") != 0)
		fail("usage: carlina-faces find MODEL SCORE");
	minimum = strtof(argv[3], &end);
	if (*end != '\0' || !(minimum > 0 && minimum <= 1))
		fail("the score must be a number up to 1");

	api = OrtGetApiBase()->GetApi(ORT_API_VERSION);
	if (api == NULL)
		fail("ONNX Runtime is too old");
	check(api->CreateEnv(ORT_LOGGING_LEVEL_ERROR, "faces", &environment));
	check(api->CreateSessionOptions(&options));
	check(api->SetIntraOpNumThreads(options, 1));
	check(api->CreateSession(environment, argv[2], options, &session));
	check(api->CreateCpuMemoryInfo(OrtArenaAllocator, OrtMemTypeDefault, &memory));
	while (find_faces(session, memory, minimum))
		;
	return EXIT_SUCCESS;
}

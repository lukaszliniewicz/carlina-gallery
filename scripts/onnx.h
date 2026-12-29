/* What scripts/faces.c and scripts/search.c have in common: a model in a file, the
 * numbers that go into it, and those that come out. After any problem, the program
 * ends with a message. */
#include <onnxruntime_c_api.h>

#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

struct model {
	OrtSession *session;
	OrtMemoryInfo *memory;
};

static const OrtApi *api;

static void
fail(const char *message)
{
	(void) fprintf(stderr, "%s\n", message);
	exit(EXIT_FAILURE);
}

static void
check(OrtStatus *status)
{
	if (status != NULL)
		fail(api->GetErrorMessage(status));
}

/* Weights that are stored in 8 bits are floats when the model works. With unpack,
 * that happens once, which is faster and needs the memory for as long as the program
 * runs. Otherwise it happens each time. */
static struct model
load_model(const char *path, int threads, int unpack)
{
	OrtEnv *environment;
	OrtSessionOptions *options;
	struct model model;

	api = OrtGetApiBase()->GetApi(ORT_API_VERSION);
	if (api == NULL)
		fail("ONNX Runtime is too old");
	check(api->CreateEnv(ORT_LOGGING_LEVEL_ERROR, "carlina", &environment));
	check(api->CreateSessionOptions(&options));
	check(api->SetIntraOpNumThreads(options, threads));
	/* Threads that wait for their next piece of work would keep the processors busy. */
	check(api->AddSessionConfigEntry(options, "session.intra_op.allow_spinning", "0"));
	check(api->AddSessionConfigEntry(options, "session.disable_quant_qdq", unpack ? "1" : "0"));
	check(api->CreateSession(environment, path, options, &model.session));
	check(api->CreateCpuMemoryInfo(OrtArenaAllocator, OrtMemTypeDefault, &model.memory));
	return model;
}

/* The caller releases what was found. */
static void
run_model(struct model model, const char *input, ONNXTensorElementDataType type, void *values, size_t bytes,
	const int64_t *shape, size_t dimensions, const char *const *names, size_t count, OrtValue **found)
{
	OrtValue *tensor = NULL;

	check(api->CreateTensorWithDataAsOrtValue(model.memory, values, bytes, shape, dimensions, type, &tensor));
	check(api->Run(model.session, NULL, &input, (const OrtValue *const *) &tensor, 1, names, count, found));
	api->ReleaseValue(tensor);
}

/* Returns the numbers in a result, which has to have as many as expected. */
static float *
numbers_in(OrtValue *found, size_t expected)
{
	OrtTensorTypeAndShapeInfo *shape;
	size_t count;
	float *values;

	check(api->GetTensorTypeAndShape(found, &shape));
	check(api->GetTensorShapeElementCount(shape, &count));
	api->ReleaseTensorTypeAndShapeInfo(shape);
	if (count != expected)
		fail("the model is another one");
	check(api->GetTensorMutableData(found, (void **) &values));
	return values;
}

static void
end_answer(void)
{
	(void) putchar('\n');
	if (fflush(stdout) != 0)
		fail("the answer could not be written");
}

static void
print_numbers(const float *values, size_t count)
{
	for (size_t index = 0; index < count; index++)
		(void) printf("%c%.6g", index == 0 ? '[' : ',', (double) values[index]);
	(void) putchar(']');
	end_answer();
}

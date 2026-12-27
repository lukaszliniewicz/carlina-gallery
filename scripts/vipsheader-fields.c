#define _POSIX_C_SOURCE 200809L

#include <vips/vips.h>

#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <math.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include <sys/stat.h>
#include <sys/types.h>

#define CONTRACT "libvips-inspection-header-v1"
#define IMAGE_FACTS_CONTRACT "libvips-image-facts-v1"
#define JPEG_CROP_RENDER_CONTRACT "libvips-jpeg-crop-render-v1"
#define MAX_MAX_BYTES UINT64_C(1099511627776)
#define MAX_PROFILE_BYTES UINT64_C(4194304)
#define MAX_DIMENSION UINT64_C(2147483647)
#define MAX_TARGET_DIMENSION UINT64_C(16384)
#define MAX_IMAGE_FACTS_OUTPUT_BYTES 4096U
#define MAX_OUTPUT_BYTES 65536U

typedef struct {
	char data[MAX_OUTPUT_BYTES];
	size_t length;
} JsonBuffer;

typedef enum {
	IMAGE_FACTS_HEADER,
	IMAGE_FACTS_DECODE,
	IMAGE_FACTS_ORIENTED_DECODE
} ImageFactsMode;

typedef struct {
	ImageFactsMode mode;
	int threads;
	uint64_t maximum_bytes;
	uint64_t maximum_width;
	uint64_t maximum_height;
	const char *path;
} ImageFactsOptions;

typedef struct {
	int threads;
	uint64_t maximum_input_bytes;
	int source_width;
	int source_height;
	int left;
	int top;
	int crop_width;
	int crop_height;
	int target_width;
	int target_height;
	int allow_upscale;
	int quality;
	int progressive;
	uint64_t maximum_output_bytes;
	const char *input_path;
	const char *output_path;
	const char *profile_path;
} JpegCropRenderOptions;

typedef struct {
	int fd;
	uint64_t bytes_written;
	uint64_t maximum_bytes;
	int failed;
} BoundedTargetState;

static const char *const header_fields[] = {
	"width",
	"height",
	"bands",
	"interpretation",
	"n-pages",
	"orientation",
	"exif-ifd2-DateTimeOriginal",
	"exif-ifd2-OffsetTimeOriginal",
	"exif-ifd2-SubSecTimeOriginal",
	"exif-ifd3-GPSLatitude",
	"exif-ifd3-GPSLatitudeRef",
	"exif-ifd3-GPSLongitude",
	"exif-ifd3-GPSLongitudeRef",
	"exif-ifd3-GPSAltitude",
	"exif-ifd3-GPSAltitudeRef",
	"exif-ifd3-GPSImgDirection",
	"exif-ifd3-GPSHPositioningError",
};

static void
ignore_log_message(const gchar *domain, GLogLevelFlags level,
	const gchar *message, gpointer user_data)
{
	(void) domain;
	(void) level;
	(void) message;
	(void) user_data;
}

static int
fail(void)
{
	static const char message[] = "media header inspection failed\n";
	(void) fwrite(message, 1, sizeof(message) - 1, stderr);
	(void) fflush(stderr);
	return EXIT_FAILURE;
}

static int
append_bytes(JsonBuffer *buffer, const char *bytes, size_t length)
{
	if (buffer->length > MAX_OUTPUT_BYTES || length > MAX_OUTPUT_BYTES - buffer->length)
		return 0;

	memcpy(buffer->data + buffer->length, bytes, length);
	buffer->length += length;
	return 1;
}

static int
append_literal(JsonBuffer *buffer, const char *literal)
{
	return append_bytes(buffer, literal, strlen(literal));
}

static int
append_json_string(JsonBuffer *buffer, const char *value)
{
	static const char hex[] = "0123456789abcdef";
	const unsigned char *cursor;

	if (value == NULL || !g_utf8_validate(value, -1, NULL) ||
		!append_literal(buffer, "\""))
		return 0;

	for (cursor = (const unsigned char *) value; *cursor != '\0'; cursor++) {
		char escaped[6];

		switch (*cursor) {
		case '"':
			if (!append_literal(buffer, "\\\""))
				return 0;
			break;
		case '\\':
			if (!append_literal(buffer, "\\\\"))
				return 0;
			break;
		case '\b':
			if (!append_literal(buffer, "\\b"))
				return 0;
			break;
		case '\f':
			if (!append_literal(buffer, "\\f"))
				return 0;
			break;
		case '\n':
			if (!append_literal(buffer, "\\n"))
				return 0;
			break;
		case '\r':
			if (!append_literal(buffer, "\\r"))
				return 0;
			break;
		case '\t':
			if (!append_literal(buffer, "\\t"))
				return 0;
			break;
		default:
			if (*cursor < 0x20) {
				escaped[0] = '\\';
				escaped[1] = 'u';
				escaped[2] = '0';
				escaped[3] = '0';
				escaped[4] = hex[*cursor >> 4];
				escaped[5] = hex[*cursor & 0x0f];
				if (!append_bytes(buffer, escaped, sizeof(escaped)))
					return 0;
			} else if (!append_bytes(buffer, (const char *) cursor, 1))
				return 0;
			break;
		}
	}

	return append_literal(buffer, "\"");
}

static int
build_header_json(VipsImage *image, JsonBuffer *buffer, int raw_mode)
{
	size_t index;

	if (!append_literal(buffer, "{\"contract\":\"" CONTRACT "\",\"fields\":{"))
		return 0;

	for (index = 0; index < sizeof(header_fields) / sizeof(header_fields[0]); index++) {
		const char *field = header_fields[index];
		char *value = NULL;

		if ((index > 0 && !append_literal(buffer, ",")) ||
			!append_json_string(buffer, field) || !append_literal(buffer, ":"))
			return 0;

		if ((raw_mode &&
			(strcmp(field, "exif-ifd2-DateTimeOriginal") == 0 ||
				strcmp(field, "exif-ifd2-OffsetTimeOriginal") == 0 ||
				strcmp(field, "exif-ifd2-SubSecTimeOriginal") == 0)) ||
			vips_image_get_typeof(image, field) == 0) {
			if (!append_literal(buffer, "null"))
				return 0;
			continue;
		}

		if (vips_image_get_as_string(image, field, &value) != 0 || value == NULL) {
			g_free(value);
			return 0;
		}
		if (!append_json_string(buffer, value)) {
			g_free(value);
			return 0;
		}
		g_free(value);
	}

	return append_literal(buffer, "}}\n");
}

static int
write_output(const char *data, size_t length)
{
	if (fwrite(data, 1, length, stdout) != length || fflush(stdout) != 0 || ferror(stdout))
		return 0;

	return 1;
}

static int
parse_maximum_bytes(const char *text, uint64_t *maximum_bytes)
{
	const unsigned char *cursor;
	uint64_t value = 0;

	if (text == NULL || text[0] == '\0')
		return 0;

	for (cursor = (const unsigned char *) text; *cursor != '\0'; cursor++) {
		uint64_t digit;

		if (*cursor < '0' || *cursor > '9')
			return 0;
		digit = (uint64_t) (*cursor - '0');
		if (value > (MAX_MAX_BYTES - digit) / 10)
			return 0;
		value = value * 10 + digit;
	}
	if (value == 0)
		return 0;

	*maximum_bytes = value;
	return 1;
}

static int
valid_input_path(const char *path, uint64_t maximum_bytes)
{
	struct stat info;

	if (path == NULL || path[0] != '/' || lstat(path, &info) != 0 ||
		!S_ISREG(info.st_mode) || info.st_size <= 0 ||
		(uint64_t) info.st_size > maximum_bytes)
		return 0;

	return 1;
}

static int
parse_positive_bounded_decimal(const char *text, uint64_t maximum, uint64_t *parsed)
{
	const unsigned char *cursor;
	uint64_t value = 0;

	if (text == NULL || text[0] == '\0' || parsed == NULL)
		return 0;

	for (cursor = (const unsigned char *) text; *cursor != '\0'; cursor++) {
		uint64_t digit;

		if (*cursor < '0' || *cursor > '9')
			return 0;
		digit = (uint64_t) (*cursor - '0');
		if (digit > maximum || value > (maximum - digit) / 10)
			return 0;
		value = value * 10 + digit;
	}

	if (value == 0)
		return 0;
	*parsed = value;
	return 1;
}

static int
parse_nonnegative_bounded_decimal(const char *text, uint64_t maximum, uint64_t *parsed)
{
	const unsigned char *cursor;
	uint64_t value = 0;

	if (text == NULL || text[0] == '\0' || parsed == NULL)
		return 0;

	for (cursor = (const unsigned char *) text; *cursor != '\0'; cursor++) {
		uint64_t digit;

		if (*cursor < '0' || *cursor > '9')
			return 0;
		digit = (uint64_t) (*cursor - '0');
		if (digit > maximum || value > (maximum - digit) / 10)
			return 0;
		value = value * 10 + digit;
	}

	*parsed = value;
	return 1;
}

static int
path_has_suffix(const char *path, const char *suffix)
{
	size_t path_length;
	size_t suffix_length;

	if (path == NULL || suffix == NULL)
		return 0;
	path_length = strlen(path);
	suffix_length = strlen(suffix);
	return path_length >= suffix_length &&
		strcmp(path + path_length - suffix_length, suffix) == 0;
}

static int
valid_profile_path(const char *path)
{
	return valid_input_path(path, MAX_PROFILE_BYTES);
}

static int
parse_jpeg_crop_render_options(int argc, char **argv, JpegCropRenderOptions *options)
{
	uint64_t threads;
	uint64_t source_width;
	uint64_t source_height;
	uint64_t left;
	uint64_t top;
	uint64_t crop_width;
	uint64_t crop_height;
	uint64_t target_width;
	uint64_t target_height;
	uint64_t allow_upscale;
	uint64_t quality;
	uint64_t progressive;

	if (argc != 19 || strcmp(argv[1], "--jpeg-crop-render-json-v1") != 0 || options == NULL)
		return 0;

	if (!parse_positive_bounded_decimal(argv[2], UINT64_C(64), &threads) ||
		!parse_maximum_bytes(argv[3], &options->maximum_input_bytes) ||
		!parse_positive_bounded_decimal(argv[4], MAX_DIMENSION, &source_width) ||
		!parse_positive_bounded_decimal(argv[5], MAX_DIMENSION, &source_height) ||
		!parse_nonnegative_bounded_decimal(argv[6], MAX_DIMENSION, &left) ||
		!parse_nonnegative_bounded_decimal(argv[7], MAX_DIMENSION, &top) ||
		!parse_positive_bounded_decimal(argv[8], MAX_DIMENSION, &crop_width) ||
		!parse_positive_bounded_decimal(argv[9], MAX_DIMENSION, &crop_height) ||
		!parse_positive_bounded_decimal(argv[10], MAX_TARGET_DIMENSION, &target_width) ||
		!parse_positive_bounded_decimal(argv[11], MAX_TARGET_DIMENSION, &target_height) ||
		!parse_nonnegative_bounded_decimal(argv[12], UINT64_C(1), &allow_upscale) ||
		!parse_positive_bounded_decimal(argv[13], UINT64_C(100), &quality) ||
		!parse_nonnegative_bounded_decimal(argv[14], UINT64_C(1), &progressive) ||
		!parse_maximum_bytes(argv[15], &options->maximum_output_bytes))
		return 0;

	if (argv[16] == NULL || argv[16][0] != '/' || !path_has_suffix(argv[16], ".v") ||
		!valid_input_path(argv[16], options->maximum_input_bytes) ||
		argv[17] == NULL || argv[17][0] != '/' || !path_has_suffix(argv[17], ".jpg") ||
		!valid_profile_path(argv[18]))
		return 0;

	if (left > source_width || top > source_height ||
		crop_width > source_width - left || crop_height > source_height - top)
		return 0;

	options->threads = (int) threads;
	options->source_width = (int) source_width;
	options->source_height = (int) source_height;
	options->left = (int) left;
	options->top = (int) top;
	options->crop_width = (int) crop_width;
	options->crop_height = (int) crop_height;
	options->target_width = (int) target_width;
	options->target_height = (int) target_height;
	options->allow_upscale = (int) allow_upscale;
	options->quality = (int) quality;
	options->progressive = (int) progressive;
	options->input_path = argv[16];
	options->output_path = argv[17];
	options->profile_path = argv[18];
	return 1;
}

static int
parse_image_facts_options(int argc, char **argv, ImageFactsOptions *options)
{
	uint64_t threads;

	if (argc != 8 || strcmp(argv[1], "--image-facts-json-v1") != 0 || options == NULL)
		return 0;

	if (strcmp(argv[2], "header") == 0)
		options->mode = IMAGE_FACTS_HEADER;
	else if (strcmp(argv[2], "decode") == 0)
		options->mode = IMAGE_FACTS_DECODE;
	else if (strcmp(argv[2], "oriented-decode") == 0)
		options->mode = IMAGE_FACTS_ORIENTED_DECODE;
	else
		return 0;

	if (!parse_positive_bounded_decimal(argv[3], UINT64_C(64), &threads) ||
		!parse_maximum_bytes(argv[4], &options->maximum_bytes) ||
		!parse_positive_bounded_decimal(argv[5], UINT64_C(2147483647),
			&options->maximum_width) ||
		!parse_positive_bounded_decimal(argv[6], UINT64_C(2147483647),
			&options->maximum_height) ||
		!valid_input_path(argv[7], options->maximum_bytes))
		return 0;

	options->threads = (int) threads;
	options->path = argv[7];
	return 1;
}

static int
image_page_count(VipsImage *image, int *pages)
{
	GType type = vips_image_get_typeof(image, "n-pages");

	if (type == 0) {
		*pages = 1;
		return 1;
	}
	if (type != G_TYPE_INT || vips_image_get_int(image, "n-pages", pages) != 0 ||
		*pages <= 0)
		return 0;

	return *pages == 1;
}

static int
build_image_facts_json(VipsImage *image, int pages, int has_icc_profile,
	JsonBuffer *buffer)
{
	const char *version = vips_version_string();
	char encoder_version[128];
	char numeric_fields[192];
	int version_length;
	int numeric_length;

	if (version == NULL)
		return 0;
	version_length = snprintf(encoder_version, sizeof(encoder_version), "vips-%s", version);
	if (version_length < 0 || (size_t) version_length >= sizeof(encoder_version))
		return 0;

	if (!append_literal(buffer, "{\"contract\":\"" IMAGE_FACTS_CONTRACT
		"\",\"encoder_version\":") ||
		!append_json_string(buffer, encoder_version) ||
		!append_literal(buffer, ",\"width\":"))
		return 0;

	numeric_length = snprintf(numeric_fields, sizeof(numeric_fields),
		"%d,\"height\":%d,\"bands\":%d,\"pages\":%d,\"icc_profile\":%s}\n",
		image->Xsize, image->Ysize, image->Bands, pages,
		has_icc_profile ? "true" : "false");
	if (numeric_length < 0 || (size_t) numeric_length >= sizeof(numeric_fields) ||
		!append_bytes(buffer, numeric_fields, (size_t) numeric_length))
		return 0;

	return buffer->length <= MAX_IMAGE_FACTS_OUTPUT_BYTES;
}

static int
image_facts_json(const ImageFactsOptions *options, const char *program_name)
{
	JsonBuffer output = {0};
	VipsImage *image = NULL;
	VipsImage *oriented_image = NULL;
	VipsImage *facts_image;
	double mean;
	int pages = 1;
	int has_icc_profile;
	int ok = 0;

	(void) g_log_set_default_handler(ignore_log_message, NULL);
	if (vips_init(program_name) != 0) {
		vips_error_clear();
		return fail();
	}

	vips_concurrency_set(options->threads);
	vips_cache_set_max(0);
	vips_cache_set_max_mem(0);
	vips_cache_set_max_files(0);

	/* Evaluating a rotated image can request source rows out of order. Keep
	 * full pixel validation, but let the loader provide random access for it. */
	image = vips_image_new_from_file(options->path,
		"access", options->mode == IMAGE_FACTS_ORIENTED_DECODE
			? VIPS_ACCESS_RANDOM : VIPS_ACCESS_SEQUENTIAL,
		"fail-on", VIPS_FAIL_ON_ERROR,
		NULL);
	facts_image = image;
	if (facts_image != NULL && options->mode == IMAGE_FACTS_ORIENTED_DECODE) {
		if (vips_autorot(image, &oriented_image, NULL) != 0)
			facts_image = NULL;
		else
			facts_image = oriented_image;
	}

	if (facts_image != NULL &&
		(facts_image->Xsize <= 0 || facts_image->Ysize <= 0 || facts_image->Bands < 1 ||
			facts_image->Bands > 8 ||
			(uint64_t) facts_image->Xsize > options->maximum_width ||
			(uint64_t) facts_image->Ysize > options->maximum_height ||
			!image_page_count(facts_image, &pages)))
		facts_image = NULL;

	if (facts_image != NULL && options->mode != IMAGE_FACTS_HEADER &&
		(vips_avg(facts_image, &mean, NULL) != 0 || !isfinite(mean)))
		facts_image = NULL;

	if (facts_image != NULL) {
		has_icc_profile = vips_image_get_typeof(facts_image, "icc-profile-data") > 0;
		ok = build_image_facts_json(facts_image, pages, has_icc_profile, &output);
	}

	if (oriented_image != NULL)
		g_object_unref(oriented_image);
	if (image != NULL)
		g_object_unref(image);
	vips_error_clear();
	vips_shutdown();

	if (!ok)
		return fail();
	if (!write_output(output.data, output.length))
		return fail();

	return EXIT_SUCCESS;
}

static int
fail_jpeg_crop_render(void)
{
	static const char message[] = "media JPEG crop render failed\n";
	(void) fwrite(message, 1, sizeof(message) - 1, stderr);
	(void) fflush(stderr);
	return EXIT_FAILURE;
}

static int
remove_created_output(const char *path, int created)
{
	if (!created)
		return 1;
	return unlink(path) == 0 || errno == ENOENT;
}

static gint64
bounded_target_write(VipsTargetCustom *target, const void *data, gint64 length,
	gpointer user_data)
{
	BoundedTargetState *state = (BoundedTargetState *) user_data;
	const unsigned char *cursor = (const unsigned char *) data;
	gint64 remaining = length;

	(void) target;
	if (state == NULL || data == NULL || length <= 0 || state->fd < 0 || state->failed ||
		state->bytes_written > state->maximum_bytes ||
		(uint64_t) length > state->maximum_bytes - state->bytes_written) {
		if (state != NULL)
			state->failed = 1;
		return -1;
	}

	while (remaining > 0) {
		size_t chunk = (uint64_t) remaining > (uint64_t) SSIZE_MAX
			? (size_t) SSIZE_MAX : (size_t) remaining;
		ssize_t written = write(state->fd, cursor, chunk);

		if (written < 0 && errno == EINTR)
			continue;
		if (written <= 0) {
			state->failed = 1;
			return -1;
		}
		state->bytes_written += (uint64_t) written;
		cursor += written;
		remaining -= written;
	}

	return length;
}

static int
jpeg_crop_render_json(const JpegCropRenderOptions *options, const char *program_name)
{
	JsonBuffer output = {0};
	BoundedTargetState target_state = {-1, 0, 0, 0};
	VipsImage *image = NULL;
	VipsImage *crop = NULL;
	VipsImage *thumbnail = NULL;
	VipsImage *decoded = NULL;
	VipsTargetCustom *target = NULL;
	struct stat output_info;
	double mean;
	int pages = 1;
	int has_icc_profile = 0;
	int output_created = 0;
	int initialized = 0;
	int ok = 0;

	(void) g_log_set_default_handler(ignore_log_message, NULL);
	if (vips_init(program_name) != 0) {
		vips_error_clear();
		return fail_jpeg_crop_render();
	}
	initialized = 1;
	vips_concurrency_set(options->threads);
	vips_cache_set_max(0);
	vips_cache_set_max_mem(0);
	vips_cache_set_max_files(0);

	image = vips_image_new_from_file(options->input_path,
		"access", VIPS_ACCESS_RANDOM,
		"fail-on", VIPS_FAIL_ON_ERROR,
		NULL);
	if (image == NULL || image->Xsize != options->source_width ||
		image->Ysize != options->source_height || image->Bands < 1 || image->Bands > 8 ||
		!image_page_count(image, &pages))
		goto cleanup;

	if (vips_extract_area(image, &crop, options->left, options->top,
		options->crop_width, options->crop_height, NULL) != 0 || crop == NULL)
		goto cleanup;
	if (vips_thumbnail_image(crop, &thumbnail, options->target_width,
		"height", options->target_height,
		"size", options->allow_upscale ? VIPS_SIZE_BOTH : VIPS_SIZE_DOWN,
		"output_profile", options->profile_path,
		NULL) != 0 || thumbnail == NULL)
		goto cleanup;

	target_state.maximum_bytes = options->maximum_output_bytes;
	target_state.fd = open(options->output_path,
		O_CREAT | O_EXCL | O_NOFOLLOW | O_WRONLY | O_CLOEXEC, 0600);
	if (target_state.fd < 0)
		goto cleanup;
	output_created = 1;
	target = vips_target_custom_new();
	if (target == NULL ||
		g_signal_connect(target, "write", G_CALLBACK(bounded_target_write), &target_state) == 0)
		goto cleanup;
	if (vips_jpegsave_target(thumbnail, VIPS_TARGET(target),
		"Q", options->quality,
		"keep", VIPS_FOREIGN_KEEP_NONE,
		"profile", options->profile_path,
		"optimize_coding", TRUE,
		"interlace", options->progressive,
		NULL) != 0 || target_state.failed)
		goto cleanup;
	if (fstat(target_state.fd, &output_info) != 0 || !S_ISREG(output_info.st_mode) ||
		output_info.st_size <= 0 || (uint64_t) output_info.st_size > options->maximum_output_bytes ||
		(uint64_t) output_info.st_size != target_state.bytes_written)
		goto cleanup;
	if (close(target_state.fd) != 0) {
		target_state.fd = -1;
		goto cleanup;
	}
	target_state.fd = -1;

	if (vips_jpegload(options->output_path, &decoded,
		"access", VIPS_ACCESS_SEQUENTIAL,
		"fail-on", VIPS_FAIL_ON_ERROR,
		"revalidate", TRUE,
		NULL) != 0)
		goto cleanup;
	if (decoded == NULL || decoded->Xsize <= 0 || decoded->Ysize <= 0 ||
		decoded->Xsize > options->target_width || decoded->Ysize > options->target_height ||
		(!options->allow_upscale &&
			(decoded->Xsize > options->crop_width || decoded->Ysize > options->crop_height)) ||
		decoded->Bands < 1 || decoded->Bands > 8 || !image_page_count(decoded, &pages))
		goto cleanup;
	has_icc_profile = vips_image_get_typeof(decoded, "icc-profile-data") > 0;
	if (!has_icc_profile || vips_avg(decoded, &mean, NULL) != 0 || !isfinite(mean))
		goto cleanup;
	if (!build_image_facts_json(decoded, pages, has_icc_profile, &output))
		goto cleanup;
	ok = 1;

cleanup:
	if (target_state.fd >= 0) {
		if (close(target_state.fd) != 0)
			ok = 0;
		target_state.fd = -1;
	}
	if (target != NULL)
		g_object_unref(target);
	if (decoded != NULL)
		g_object_unref(decoded);
	if (thumbnail != NULL)
		g_object_unref(thumbnail);
	if (crop != NULL)
		g_object_unref(crop);
	if (image != NULL)
		g_object_unref(image);
	if (initialized) {
		vips_error_clear();
		vips_shutdown();
	}
	if (!ok) {
		if (!remove_created_output(options->output_path, output_created))
			return fail_jpeg_crop_render();
		return fail_jpeg_crop_render();
	}
	if (!write_output(output.data, output.length)) {
		if (!remove_created_output(options->output_path, output_created))
			return fail_jpeg_crop_render();
		return fail_jpeg_crop_render();
	}
	return EXIT_SUCCESS;
}

int
main(int argc, char **argv)
{
	static const char contract_line[] = CONTRACT "\n";
	static const char image_facts_contract_line[] = IMAGE_FACTS_CONTRACT "\n";
	static const char jpeg_crop_render_contract_line[] = JPEG_CROP_RENDER_CONTRACT "\n";
	JsonBuffer output = {0};
	ImageFactsOptions image_facts_options;
	JpegCropRenderOptions jpeg_crop_render_options;
	VipsImage *image = NULL;
	uint64_t maximum_bytes;
	int raw_mode;
	int initialized = 0;
	int ok = 0;

	(void) signal(SIGPIPE, SIG_IGN);
	if (argc == 2 && strcmp(argv[1], "--inspection-contract") == 0)
		return write_output(contract_line, sizeof(contract_line) - 1) ? EXIT_SUCCESS : fail();
	if (argc == 2 && strcmp(argv[1], "--image-facts-contract") == 0)
		return write_output(image_facts_contract_line,
			sizeof(image_facts_contract_line) - 1) ? EXIT_SUCCESS : fail();
	if (argc == 2 && strcmp(argv[1], "--jpeg-crop-render-contract") == 0)
		return write_output(jpeg_crop_render_contract_line,
			sizeof(jpeg_crop_render_contract_line) - 1) ? EXIT_SUCCESS : fail_jpeg_crop_render();
	if (argc == 8 && strcmp(argv[1], "--image-facts-json-v1") == 0) {
		if (!parse_image_facts_options(argc, argv, &image_facts_options))
			return fail();
		return image_facts_json(&image_facts_options, argv[0]);
	}
	if (argc == 19 && strcmp(argv[1], "--jpeg-crop-render-json-v1") == 0) {
		if (!parse_jpeg_crop_render_options(argc, argv, &jpeg_crop_render_options))
			return fail_jpeg_crop_render();
		return jpeg_crop_render_json(&jpeg_crop_render_options, argv[0]);
	}
	if (argc != 5 || strcmp(argv[1], "--inspection-json-v1") != 0 ||
		(strcmp(argv[2], "raster") != 0 && strcmp(argv[2], "raw") != 0) ||
		!parse_maximum_bytes(argv[3], &maximum_bytes) || !valid_input_path(argv[4], maximum_bytes))
		return fail();
	raw_mode = strcmp(argv[2], "raw") == 0;

	(void) g_log_set_default_handler(ignore_log_message, NULL);
	if (vips_init(argv[0]) != 0) {
		vips_error_clear();
		return fail();
	}
	initialized = 1;
	vips_concurrency_set(1);
	vips_cache_set_max(0);
	vips_cache_set_max_mem(0);
	vips_cache_set_max_files(0);

	image = vips_image_new_from_file(argv[4], NULL);
	if (image != NULL)
		ok = build_header_json(image, &output, raw_mode);

	if (image != NULL)
		g_object_unref(image);
	if (initialized) {
		vips_error_clear();
		vips_shutdown();
	}
	if (!ok)
		return fail();
	if (!write_output(output.data, output.length))
		return fail();

	return EXIT_SUCCESS;
}

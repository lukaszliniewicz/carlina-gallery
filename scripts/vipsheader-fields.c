#define _POSIX_C_SOURCE 200809L

#include <vips/vips.h>

#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/types.h>

#define CONTRACT "libvips-inspection-header-v2"
#define MAX_MAX_BYTES UINT64_C(1099511627776)
#define MAX_FIELD_BYTES 1024U
/* One block of EXIF, XMP or IPTC. The gallery reads them itself. */
#define MAX_BLOCK_BYTES 1048576U
#define MAX_OUTPUT_BYTES (65536U + 3U * 4U * ((MAX_BLOCK_BYTES + 2U) / 3U))

typedef struct {
	char data[MAX_OUTPUT_BYTES];
	size_t length;
} JsonBuffer;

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
	"raw-lens",
};

static const char *const blocks[][2] = {
	{"exif", "exif-data"},
	{"xmp", "xmp-data"},
	{"iptc", "iptc-data"},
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

/* Photos without a block, and blocks that are too long, get null. */
static int
append_block(JsonBuffer *buffer, VipsImage *image, const char *name)
{
	const void *data;
	size_t length;
	gchar *encoded;
	int ok;

	if (vips_image_get_typeof(image, name) != VIPS_TYPE_BLOB)
		return append_literal(buffer, "null");
	if (vips_image_get_blob(image, name, &data, &length) != 0)
		return 0;
	if (length == 0 || length > MAX_BLOCK_BYTES)
		return append_literal(buffer, "null");

	encoded = g_base64_encode(data, length);
	ok = append_literal(buffer, "\"") && append_literal(buffer, encoded) &&
		append_literal(buffer, "\"");
	g_free(encoded);
	return ok;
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
		gchar *text;
		int ok;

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
		/* Damaged text is no reason to refuse the photo. */
		text = g_utf8_make_valid(value, (gssize) strnlen(value, MAX_FIELD_BYTES));
		g_free(value);
		ok = append_json_string(buffer, text);
		g_free(text);
		if (!ok)
			return 0;
	}

	if (!append_literal(buffer, "},\"blocks\":{"))
		return 0;
	for (index = 0; index < sizeof(blocks) / sizeof(blocks[0]); index++) {
		if ((index > 0 && !append_literal(buffer, ",")) ||
			!append_json_string(buffer, blocks[index][0]) || !append_literal(buffer, ":") ||
			!append_block(buffer, image, blocks[index][1]))
			return 0;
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

int
main(int argc, char **argv)
{
	static const char contract_line[] = CONTRACT "\n";
	static JsonBuffer output;
	VipsImage *image = NULL;
	uint64_t maximum_bytes;
	int raw_mode;
	int initialized = 0;
	int ok = 0;

	(void) signal(SIGPIPE, SIG_IGN);
	if (argc == 2 && strcmp(argv[1], "--inspection-contract") == 0)
		return write_output(contract_line, sizeof(contract_line) - 1) ? EXIT_SUCCESS : fail();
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

/* Makes pictures of photos, or of parts of them, all in one process.
 *
 *   carlina-pictures PROFILE PHOTO FILE LONGEST[,LEFT,TOP,WIDTH,HEIGHT]...
 *
 * Every FILE becomes an upright picture of the PHOTO before it, in the colours of
 * the ICC file PROFILE unless that is empty, and its width and height are printed.
 * The names can have options for libvips in brackets, and that of a FILE decides on
 * the format. FILE[jpegli=QUALITY] is a JPEG by jpegli. LONGEST is the length of the
 * longer side: what has more pixels is made smaller, and nothing is made larger.
 * Transparent parts become white. With 0, all pixels keep their size, colour and
 * transparency. The numbers of a part are pixels of the upright photo. A PHOTO that
 * comes several times in a row is decoded once. */
#include <vips/vips.h>

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

/* In jpegli.cpp. */
int save_with_jpegli(VipsImage *picture, const char *file, int quality);

static int
save(VipsImage *picture, const char *file)
{
	const char *options = strrchr(file, '[');
	int quality, result;
	char end;

	if (options != NULL && sscanf(options, "[jpegli=%d]%c", &quality, &end) == 1) {
		char *name = g_strndup(file, options - file);

		result = save_with_jpegli(picture, name, quality);
		g_free(name);
	}
	else
		result = vips_image_write_to_file(picture, file, NULL);
	if (result == 0) {
		(void) printf("%d %d\n", vips_image_get_width(picture), vips_image_get_height(picture));
		/* The reason of a failure comes last. */
		(void) fflush(stdout);
	}
	return result;
}

static int
make_picture(const char *profile, VipsImage *photo, const char *file, const char *wanted)
{
	/* What this returns is freed together with the context. */
	VipsObject *context = VIPS_OBJECT(vips_image_new());
	VipsImage **step = (VipsImage **) vips_object_local_array(context, 4);
	int longest, left, top, width, height;
	char end;
	int numbers = sscanf(wanted, "%d,%d,%d,%d,%d%c", &longest, &left, &top, &width, &height, &end);
	int result = -1;

	if ((numbers == 1 || numbers == 5) && vips_autorot(photo, &step[0], NULL) == 0) {
		if (numbers == 1) {
			left = top = 0;
			width = step[0]->Xsize;
			height = step[0]->Ysize;
		}
		if (numbers == 1 && longest == 0)
			result = save(step[0], file);
		else if (vips_extract_area(step[0], &step[1], left, top, width, height, NULL) == 0 &&
			vips_thumbnail_image(step[1], &step[2], longest, "height", longest, "size", VIPS_SIZE_DOWN,
				*profile == '\0' ? NULL : "output_profile", profile, NULL) == 0) {
			VipsArrayDouble *white = vips_array_double_newv(1, 255.0);

			if (!vips_image_hasalpha(step[2]))
				result = save(step[2], file);
			else if (vips_flatten(step[2], &step[3], "background", white, NULL) == 0)
				result = save(step[3], file);
			vips_area_unref(VIPS_AREA(white));
		}
	}
	g_object_unref(context);
	return result;
}

int
main(int argc, char **argv)
{
	VipsImage *photo = NULL;
	int result = 0;

	if (argc < 5 || argc % 3 != 2 || vips_init(argv[0]) != 0)
		return EXIT_FAILURE;
	vips_concurrency_set(1);
	for (int index = 2; index < argc && result == 0; index += 3) {
		if (photo == NULL || strcmp(argv[index], argv[index - 3]) != 0) {
			g_clear_object(&photo);
			/* Whatever the options say, the pixels are needed several times. */
			photo = vips_image_new_from_file(argv[index], "access", VIPS_ACCESS_RANDOM, NULL);
		}
		result = photo == NULL ? -1 : make_picture(argv[1], photo, argv[index + 1], argv[index + 2]);
	}
	g_clear_object(&photo);
	/* The gallery looks for words such as "out of memory" in this. */
	if (result != 0)
		(void) fprintf(stderr, "%s", vips_error_buffer());
	vips_shutdown();
	return result == 0 ? EXIT_SUCCESS : EXIT_FAILURE;
}

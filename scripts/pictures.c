/* Makes smaller pictures of decoded photos, or of parts of them, all in one
 * process.
 *
 *   carlina-pictures PROFILE PHOTO FILE LONGEST[,LEFT,TOP,WIDTH,HEIGHT]...
 *
 * PHOTO is a file of libvips, so all its pixels are at hand. Every FILE becomes an
 * upright picture of the PHOTO before it, in the colours of the ICC file PROFILE
 * unless that is empty. The name decides on the format and can have options for
 * libvips in brackets. LONGEST is the length of the longer side: what has more
 * pixels is made smaller, and nothing is made larger. The numbers of a part are
 * pixels of the upright photo. */
#include <vips/vips.h>

#include <stdio.h>
#include <stdlib.h>

static int
make_picture(const char *profile, const char *photo, const char *file, const char *wanted)
{
	/* What this returns is freed together with the context. */
	VipsObject *context = VIPS_OBJECT(vips_image_new());
	VipsImage **step = (VipsImage **) vips_object_local_array(context, 4);
	int longest, left, top, width, height;
	char end;
	int numbers = sscanf(wanted, "%d,%d,%d,%d,%d%c", &longest, &left, &top, &width, &height, &end);
	int result = -1;

	step[0] = vips_image_new_from_file(photo, NULL);
	if ((numbers == 1 || numbers == 5) && step[0] != NULL && vips_autorot(step[0], &step[1], NULL) == 0) {
		if (numbers == 1) {
			left = top = 0;
			width = step[1]->Xsize;
			height = step[1]->Ysize;
		}
		if (vips_extract_area(step[1], &step[2], left, top, width, height, NULL) == 0 &&
			vips_thumbnail_image(step[2], &step[3], longest, "height", longest, "size", VIPS_SIZE_DOWN,
				*profile == '\0' ? NULL : "output_profile", profile, NULL) == 0)
			result = vips_image_write_to_file(step[3], file, NULL);
	}
	g_object_unref(context);
	return result;
}

int
main(int argc, char **argv)
{
	int result = 0;

	if (argc < 5 || argc % 3 != 2 || vips_init(argv[0]) != 0)
		return EXIT_FAILURE;
	vips_concurrency_set(1);
	for (int index = 2; index < argc && result == 0; index += 3)
		result = make_picture(argv[1], argv[index], argv[index + 1], argv[index + 2]);
	/* The gallery looks for words such as "out of memory" in this. */
	if (result != 0)
		(void) fprintf(stderr, "%s", vips_error_buffer());
	vips_shutdown();
	return result == 0 ? EXIT_SUCCESS : EXIT_FAILURE;
}

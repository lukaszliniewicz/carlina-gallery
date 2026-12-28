/* Writes pictures as JPEG with jpegli, whose files are smaller than those of
 * libjpeg-turbo at the same quality. Both libraries have the interface of libjpeg,
 * but every name of this one starts with jpegli_. libvips goes on using the other. */
#include <vips/vips.h>

#include <lib/jpegli/encode.h>

/* The quality means the same as for cjpegli, the program that comes with jpegli.
 * jpegli_set_quality() would use other tables. An error inside jpegli prints its
 * reason and ends the program. */
extern "C" int
save_with_jpegli(VipsImage *picture, const char *file, int quality)
{
	if (picture->Bands != 3 || picture->BandFmt != VIPS_FORMAT_UCHAR) {
		vips_error("jpegli", "the picture does not have three colours with 8 bits");
		return -1;
	}
	VipsImage *pixels = vips_image_copy_memory(picture);
	if (pixels == nullptr)
		return -1;

	jpeg_error_mgr errors;
	jpeg_compress_struct encoder;
	unsigned char *contents = nullptr;
	unsigned long length = 0;
	encoder.err = jpegli_std_error(&errors);
	jpegli_create_compress(&encoder);
	jpegli_mem_dest(&encoder, &contents, &length);
	encoder.image_width = pixels->Xsize;
	encoder.image_height = pixels->Ysize;
	encoder.input_components = 3;
	encoder.in_color_space = JCS_RGB;
	jpegli_set_defaults(&encoder);
	jpegli_set_distance(&encoder, jpegli_quality_to_distance(quality), TRUE);
	encoder.optimize_coding = TRUE;
	jpegli_start_compress(&encoder, TRUE);
	if (vips_image_get_typeof(pixels, VIPS_META_ICC_NAME) != 0) {
		const void *profile;
		size_t bytes;
		if (vips_image_get_blob(pixels, VIPS_META_ICC_NAME, &profile, &bytes) == 0)
			jpegli_write_icc_profile(&encoder, static_cast<const JOCTET *>(profile), bytes);
	}
	while (encoder.next_scanline < encoder.image_height) {
		JSAMPROW row = VIPS_IMAGE_ADDR(pixels, 0, encoder.next_scanline);
		jpegli_write_scanlines(&encoder, &row, 1);
	}
	jpegli_finish_compress(&encoder);
	jpegli_destroy_compress(&encoder);
	g_object_unref(pixels);

	VipsTarget *target = vips_target_new_to_file(file);
	int result = target == nullptr || vips_target_write(target, contents, length) != 0 || vips_target_end(target) != 0 ? -1 : 0;
	VIPS_UNREF(target);
	free(contents);
	return result;
}

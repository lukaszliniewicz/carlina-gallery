#include <algorithm>
#include <array>
#include <cerrno>
#include <cstdint>
#include <cstdio>
#include <cstring>
#include <fcntl.h>
#include <iostream>
#include <memory>
#include <new>
#include <string>
#include <sys/stat.h>
#include <unistd.h>
#include <vector>

#include <lcms2.h>
#include <libraw/libraw.h>

namespace {

constexpr std::uint64_t kMaximumInputBytes = std::uint64_t{1} << 40;

bool is_runtime_version_for(const char *runtime_version,
                            const char *numeric_version) {
  if (runtime_version == nullptr || numeric_version == nullptr) {
    return false;
  }

  const std::size_t numeric_length = std::strlen(numeric_version);
  if (std::strncmp(runtime_version, numeric_version, numeric_length) != 0) {
    return false;
  }

  const char *suffix = runtime_version + numeric_length;
  if (*suffix == '\0') {
    return true;
  }
  if (*suffix != '-') {
    return false;
  }
  ++suffix;
  if (*suffix == '\0') {
    return false;
  }

  for (; *suffix != '\0'; ++suffix) {
    if ((*suffix < 'A' || *suffix > 'Z') &&
        (*suffix < 'a' || *suffix > 'z') &&
        (*suffix < '0' || *suffix > '9')) {
      return false;
    }
  }

  return true;
}

const char *json_bool(bool value) {
  return value ? "true" : "false";
}

bool parse_maximum_bytes(const char *text, std::uint64_t &maximum_bytes) {
  if (text == nullptr || *text == '\0') {
    return false;
  }

  std::uint64_t parsed = 0;
  for (const unsigned char *cursor =
           reinterpret_cast<const unsigned char *>(text);
       *cursor != '\0'; ++cursor) {
    if (*cursor < '0' || *cursor > '9') {
      return false;
    }

    const std::uint64_t digit = static_cast<std::uint64_t>(*cursor - '0');
    if (parsed > (kMaximumInputBytes - digit) / 10) {
      return false;
    }
    parsed = parsed * 10 + digit;
  }

  if (parsed == 0) {
    return false;
  }
  maximum_bytes = parsed;
  return true;
}

bool preflight_file(const char *path, std::uint64_t maximum_bytes) {
  const int descriptor = ::open(path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
  if (descriptor < 0) {
    return false;
  }

  struct stat metadata {};
  const bool valid = ::fstat(descriptor, &metadata) == 0 &&
                     S_ISREG(metadata.st_mode) && metadata.st_size > 0 &&
                     static_cast<std::uint64_t>(metadata.st_size) <=
                         maximum_bytes;
  const int close_result = ::close(descriptor);
  return valid && close_result == 0;
}

struct Field {
  bool saw_invalid = false;
  bool saw_different_valid = false;
  bool has_valid_value = false;
  std::string value;

  void invalid() noexcept { saw_invalid = true; }

  void valid(const std::string &candidate) {
    if (!has_valid_value) {
      value = candidate;
      has_valid_value = true;
    } else if (value != candidate) {
      saw_different_valid = true;
    }
  }

  const char *state() const noexcept {
    if (saw_different_valid) {
      return "ambiguous";
    }
    if (saw_invalid) {
      return "invalid";
    }
    return has_valid_value ? "present" : "absent";
  }
};

struct Capture {
  Field datetime_original;
  Field offset_original;
  Field subsecond_original;

  bool empty() const noexcept {
    return std::strcmp(datetime_original.state(), "absent") == 0 &&
           std::strcmp(offset_original.state(), "absent") == 0 &&
           std::strcmp(subsecond_original.state(), "absent") == 0;
  }
};

struct Captures {
  Capture camera;
  // The RAW files of some phones have no directory of their own for the camera.
  Capture first;
};

// LibRaw marks the tags of the first directory of a TIFF with this.
constexpr int kFirstDirectory = 1 << 20;

Field *field_for_tag(Captures &captures, int tag) noexcept {
  const bool in_first = (tag & ~0xffff) == kFirstDirectory;
  Capture &capture = in_first ? captures.first : captures.camera;
  switch (in_first ? tag & 0xffff : tag) {
  case 0x9003:
    return &capture.datetime_original;
  case 0x9011:
    return &capture.offset_original;
  case 0x9291:
    return &capture.subsecond_original;
  default:
    return nullptr;
  }
}

// In pinned LibRaw 0.22.2, ifp is the active LibRaw stream at tag data, not a
// FILE*. LibRaw restores its parser position after this callback returns.
void exif_callback(void *context, int tag, int type, int len,
                   unsigned int order, void *ifp, INT64 base) {
  (void)order;
  (void)base;
  if (context == nullptr) {
    return;
  }

  Field *field = field_for_tag(*static_cast<Captures *>(context), tag);
  if (field == nullptr) {
    return;
  }
  if (type != 2 || len < 1 || len > 64 || ifp == nullptr) {
    field->invalid();
    return;
  }

  std::array<unsigned char, 64> bytes{};
  auto *stream = static_cast<LibRaw_abstract_datastream *>(ifp);
  if (stream->read(bytes.data(), 1, static_cast<std::size_t>(len)) != len) {
    field->invalid();
    return;
  }

  std::size_t value_length = static_cast<std::size_t>(len);
  while (value_length > 0 && bytes[value_length - 1] == '\0') {
    --value_length;
  }
  for (std::size_t index = 0; index < value_length; ++index) {
    const unsigned char byte = bytes[index];
    if (byte == '\0' || byte < 0x20 || byte > 0x7e) {
      field->invalid();
      return;
    }
  }

  try {
    field->valid(std::string(reinterpret_cast<const char *>(bytes.data()),
                             value_length));
  } catch (...) {
    field->invalid();
  }
}

int fail(const char *classification) {
  std::fprintf(stderr, "libraw capture error: %s\n", classification);
  return 1;
}

// The gallery tries again later if it reads this.
constexpr const char *kOutOfMemory = "out of memory";

// LibRaw has two answers for that, depending on who asked for the memory.
bool out_of_memory(int status) {
  return status == LIBRAW_UNSUFFICIENT_MEMORY || status == LIBRAW_MEMPOOL_OVERFLOW;
}

void write_json_string(const std::string &value) {
  std::cout.put('"');
  for (const unsigned char byte : value) {
    if (byte == '"' || byte == '\\') {
      std::cout.put('\\');
    }
    std::cout.put(static_cast<char>(byte));
  }
  std::cout.put('"');
}

void write_field(const char *name, const Field &field) {
  std::cout << '"' << name << "\":{\"state\":\"" << field.state() << '"';
  if (std::strcmp(field.state(), "present") == 0) {
    std::cout << ",\"value\":";
    write_json_string(field.value);
  }
  std::cout.put('}');
}

int run_capabilities() {
  const char *runtime_version = libraw_version();
  const int version_number = libraw_versionNumber();
  const int capabilities = libraw_capabilities();

  if (version_number < 0 || capabilities < 0) {
    return fail("capabilities");
  }

  const unsigned int numeric_version = static_cast<unsigned int>(version_number);
  char version[sizeof("255.255.255")];
  const int version_length = std::snprintf(
      version, sizeof(version), "%u.%u.%u", (numeric_version >> 16) & 0xffU,
      (numeric_version >> 8) & 0xffU, numeric_version & 0xffU);
  if (version_length < 0 ||
      static_cast<std::size_t>(version_length) >= sizeof(version) ||
      !is_runtime_version_for(runtime_version, version)) {
    return fail("capabilities");
  }

  const int output_length = std::printf(
      "{\"version\":\"%s\",\"version_number\":%d,\"capabilities\":%d,"
      "\"zlib\":%s,\"jpeg\":%s,\"dngsdk\":%s,\"rawspeed\":%s,"
      "\"x3ftools\":%s,\"capture_metadata_contract\":"
      "\"libraw-exif-capture-v1\"}\n",
      version, version_number, capabilities,
      json_bool((capabilities & LIBRAW_CAPS_ZLIB) != 0),
      json_bool((capabilities & LIBRAW_CAPS_JPEG) != 0),
      json_bool((capabilities & LIBRAW_CAPS_DNGSDK) != 0),
      json_bool((capabilities & LIBRAW_CAPS_RAWSPEED) != 0),
      json_bool((capabilities & LIBRAW_CAPS_X3FTOOLS) != 0));
  return output_length < 0 ? fail("output") : 0;
}

int run_capture(const char *path, std::uint64_t maximum_bytes) {
  if (path == nullptr || path[0] != '/' ||
      !preflight_file(path, maximum_bytes)) {
    return fail("input_file");
  }

  Captures captures;
  LibRaw raw;
  raw.set_exifparser_handler(exif_callback, &captures);
  if (raw.open_file(path) != LIBRAW_SUCCESS) {
    return fail("open_file");
  }
  const Capture &capture =
      captures.camera.empty() ? captures.first : captures.camera;

  std::cout << "{\"contract\":\"libraw-exif-capture-v1\",\"fields\":{";
  write_field("datetime_original", capture.datetime_original);
  std::cout.put(',');
  write_field("offset_original", capture.offset_original);
  std::cout.put(',');
  write_field("subsecond_original", capture.subsecond_original);
  std::cout << "}}\n";
  return std::cout ? 0 : fail("output");
}

// Most cameras put a finished JPEG into a RAW file. With
//
//   --camera-picture MAXIMUM_BYTES RAW_FILE JPEG_FILE
//
// it is written to JPEG_FILE if it shows the whole photo with all its pixels, and
// its upright width and height are printed. Otherwise nothing is written or printed.

using Bytes = std::vector<unsigned char>;

// The JPEG lacks a few rows at the edge that LibRaw develops: one in a hundred with
// Nikon. A smaller picture was made for the screen of the camera.
constexpr int kAllPixelsPercent = 90;

struct Jpeg {
  int width = 0;
  int height = 0;
  int orientation = 0;  // As in EXIF, or 0 if the JPEG does not have it.
  bool has_profile = false;
  Bytes tables;            // The segments without which nobody can decode it.
  std::size_t pixels = 0;  // Where the rest begins.
};

unsigned int number(const unsigned char *bytes, int count, bool little = false) {
  unsigned int value = 0;
  for (int index = 0; index < count; ++index) {
    value = value << 8 | bytes[little ? count - 1 - index : index];
  }
  return value;
}

// The orientation in the first directory of an EXIF block, or 0.
int exif_orientation(const unsigned char *block, std::size_t size) {
  if (size < 14 || std::memcmp(block, "Exif\0\0", 6) != 0) {
    return 0;
  }
  const unsigned char *tiff = block + 6;
  size -= 6;
  const bool little = tiff[0] == 'I';
  const std::size_t directory = number(tiff + 4, 4, little);
  if (directory > size - 2) {
    return 0;
  }
  const std::size_t entries = number(tiff + directory, 2, little);
  for (std::size_t index = 0; index < entries; ++index) {
    const std::size_t entry = directory + 2 + index * 12;
    if (entry + 12 > size) {
      return 0;
    }
    if (number(tiff + entry, 2, little) == 0x0112) {
      const unsigned int value = number(tiff + entry + 8, 2, little);
      return value <= 8 ? static_cast<int>(value) : 0;
    }
  }
  return 0;
}

// Reads what comes before the pixels. Other metadata than the profile is left out,
// because the gallery reads that of the RAW file.
bool read_jpeg(const unsigned char *data, std::size_t size, Jpeg &jpeg) {
  if (size < 4 || number(data, 2) != 0xffd8) {
    return false;
  }
  for (std::size_t at = 2; at + 4 <= size;) {
    const unsigned int marker = data[at + 1];
    if (data[at] != 0xff) {
      return false;
    }
    if (marker == 0xff) {
      ++at;
      continue;
    }
    if (marker == 0xda) {
      jpeg.pixels = at;
      return jpeg.width > 0 && jpeg.height > 0;
    }
    const std::size_t length = number(data + at + 2, 2);
    if (marker < 0xc0 || (marker >= 0xd0 && marker <= 0xd9) || length < 2 ||
        length > size - at - 2) {
      return false;
    }
    const unsigned char *segment = data + at + 4;
    const std::size_t inside = length - 2;
    bool keep = true;
    if (marker == 0xe1) {
      keep = false;
      if (jpeg.orientation == 0) {
        jpeg.orientation = exif_orientation(segment, inside);
      }
    } else if (marker == 0xe2) {
      keep = inside > 14 && std::memcmp(segment, "ICC_PROFILE", 12) == 0;
      jpeg.has_profile = jpeg.has_profile || keep;
    } else if (marker == 0xfe || (marker >= 0xe3 && marker <= 0xef)) {
      keep = marker == 0xee;  // Adobe's says how the colours are stored.
    } else if (marker <= 0xcf && marker != 0xc4 && marker != 0xc8 &&
               marker != 0xcc) {
      if (inside < 6 || segment[0] != 8 || (segment[5] != 1 && segment[5] != 3)) {
        return false;
      }
      jpeg.height = static_cast<int>(number(segment + 1, 2));
      jpeg.width = static_cast<int>(number(segment + 3, 2));
    }
    if (keep) {
      jpeg.tables.insert(jpeg.tables.end(), data + at, data + at + 2 + length);
    }
    at += 2 + length;
  }
  return false;
}

// How the JPEG has to be turned, if the upright photo has this size. Most cameras
// store it as the sensor saw it and say in the RAW file only how they were held.
int orientation_of(const Jpeg &jpeg, int flip, int width, int height) {
  // The flips of LibRaw in the numbers of EXIF.
  constexpr char kOrientations[] = "12435867";
  const int orientation = jpeg.orientation != 0
                              ? jpeg.orientation
                              : kOrientations[flip & 7] - '0';
  const bool upright_already = jpeg.width != jpeg.height &&
                               (jpeg.width > jpeg.height) == (width > height);
  return orientation >= 5 && upright_already ? 1 : orientation;
}

void add_segment(Bytes &file, unsigned char marker, const Bytes &contents) {
  const std::size_t length = contents.size() + 2;
  file.insert(file.end(), {0xff, marker, static_cast<unsigned char>(length >> 8),
                           static_cast<unsigned char>(length)});
  file.insert(file.end(), contents.begin(), contents.end());
}

Bytes orientation_block(int orientation) {
  return {'E', 'x', 'i', 'f', 0, 0, 'M', 'M', 0, 42, 0, 0, 0, 8, 0, 1,
          0x01, 0x12, 0, 3, 0, 0, 0, 1, 0, static_cast<unsigned char>(orientation),
          0, 0, 0, 0, 0, 0};
}

// Cameras that are set to Adobe RGB say so in the RAW file and not in the JPEG. All values
// here are fixed, so this fails only if there is too little memory.
Bytes adobe_rgb_block() {
  const cmsCIExyY white{0.3127, 0.3290, 1.0};
  const cmsCIExyYTRIPLE primaries{{0.64, 0.33, 1.0}, {0.21, 0.71, 1.0}, {0.15, 0.06, 1.0}};
  const std::unique_ptr<cmsToneCurve, void (*)(cmsToneCurve *)> gamma(
      cmsBuildGamma(nullptr, 563.0 / 256.0), cmsFreeToneCurve);
  if (!gamma) {
    throw std::bad_alloc();
  }
  cmsToneCurve *const curves[3] = {gamma.get(), gamma.get(), gamma.get()};
  const std::unique_ptr<void, cmsBool (*)(cmsHPROFILE)> profile(
      cmsCreateRGBProfile(&white, &primaries, curves), cmsCloseProfile);
  cmsUInt32Number size = 0;
  if (!profile || !cmsSaveProfileToMem(profile.get(), nullptr, &size)) {
    throw std::bad_alloc();
  }
  Bytes block{'I', 'C', 'C', '_', 'P', 'R', 'O', 'F', 'I', 'L', 'E', 0, 1, 1};
  const std::size_t name = block.size();
  block.resize(name + size);
  if (!cmsSaveProfileToMem(profile.get(), block.data() + name, &size)) {
    throw std::bad_alloc();
  }
  return block;
}

Bytes camera_picture(const unsigned char *data, std::size_t size, const Jpeg &jpeg,
                     int orientation, bool adobe_rgb) {
  Bytes file{0xff, 0xd8};
  add_segment(file, 0xe1, orientation_block(orientation));
  if (adobe_rgb && !jpeg.has_profile) {
    add_segment(file, 0xe2, adobe_rgb_block());
  }
  file.insert(file.end(), jpeg.tables.begin(), jpeg.tables.end());
  file.insert(file.end(), data + jpeg.pixels, data + size);
  return file;
}

// The gallery looks for the reason in this, such as a full disk.
int fail_to_write() {
  std::fprintf(stderr, "libraw camera picture error: %s\n", std::strerror(errno));
  return 1;
}

int write_new_file(const char *path, const Bytes &contents) {
  const int file = ::open(path, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC, 0600);
  if (file < 0) {
    return fail_to_write();
  }
  for (std::size_t done = 0; done < contents.size();) {
    const ssize_t count =
        ::write(file, contents.data() + done, contents.size() - done);
    if (count < 0 && errno != EINTR) {
      const int failed = fail_to_write();
      ::close(file);
      return failed;
    }
    done += static_cast<std::size_t>(std::max<ssize_t>(count, 0));
  }
  return ::close(file) == 0 ? 0 : fail_to_write();
}

int run_camera_picture(const char *path, std::uint64_t maximum_bytes,
                       const char *output) {
  if (!preflight_file(path, maximum_bytes)) {
    return fail("input_file");
  }
  LibRaw raw;
  int status = raw.open_file(path);
  if (status == LIBRAW_SUCCESS) {
    status = raw.adjust_sizes_info_only();
  }
  if (status != LIBRAW_SUCCESS) {
    return fail(out_of_memory(status) ? kOutOfMemory : "open_file");
  }
  // The size that LibRaw would develop, which is upright.
  const int width = raw.imgdata.sizes.iwidth;
  const int height = raw.imgdata.sizes.iheight;
  const auto &list = raw.imgdata.thumbs_list;
  std::vector<int> pictures;
  for (int index = 0; index < list.thumbcount; ++index) {
    if (list.thumblist[index].tformat == LIBRAW_INTERNAL_THUMBNAIL_JPEG) {
      pictures.push_back(index);
    }
  }
  std::stable_sort(pictures.begin(), pictures.end(), [&](int one, int other) {
    return list.thumblist[one].tlength > list.thumblist[other].tlength;
  });
  for (const int index : pictures) {
    const auto &found = raw.imgdata.thumbnail;
    status = raw.unpack_thumb_ex(index);
    if (out_of_memory(status)) {
      return fail(kOutOfMemory);
    }
    if (status != LIBRAW_SUCCESS ||
        found.tformat != LIBRAW_THUMBNAIL_JPEG || found.thumb == nullptr) {
      continue;
    }
    const auto *data = reinterpret_cast<const unsigned char *>(found.thumb);
    Jpeg jpeg;
    if (!read_jpeg(data, found.tlength, jpeg)) {
      continue;
    }
    const int orientation =
        orientation_of(jpeg, raw.imgdata.sizes.flip, width, height);
    if (orientation >= 5) {
      std::swap(jpeg.width, jpeg.height);
    }
    if (std::int64_t{jpeg.width} * 100 < std::int64_t{width} * kAllPixelsPercent ||
        std::int64_t{jpeg.height} * 100 < std::int64_t{height} * kAllPixelsPercent) {
      continue;
    }
    const bool adobe_rgb =
        raw.imgdata.makernotes.common.ColorSpace == LIBRAW_COLORSPACE_AdobeRGB;
    if (write_new_file(output, camera_picture(data, found.tlength, jpeg, orientation,
                                              adobe_rgb)) != 0) {
      return 1;
    }
    return std::printf("%d %d\n", jpeg.width, jpeg.height) < 0 ? fail("output") : 0;
  }
  return 0;
}

int run(int argc, char **argv) {
  if (argc == 1) {
    return run_capabilities();
  }

  std::uint64_t maximum_bytes = 0;
  if (argc < 4 || argv == nullptr || !parse_maximum_bytes(argv[2], maximum_bytes) ||
      argv[3] == nullptr || argv[3][0] != '/') {
    return fail("arguments");
  }
  if (argc == 4 && std::strcmp(argv[1], "--capture-metadata") == 0) {
    return run_capture(argv[3], maximum_bytes);
  }
  if (argc == 5 && std::strcmp(argv[1], "--camera-picture") == 0 &&
      argv[4][0] == '/') {
    return run_camera_picture(argv[3], maximum_bytes, argv[4]);
  }
  return fail("arguments");
}

}  // namespace

int main(int argc, char **argv) {
  try {
    return run(argc, argv);
  } catch (const std::bad_alloc &) {
    return fail(kOutOfMemory);
  } catch (...) {
    return fail("internal");
  }
}

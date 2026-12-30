#include <array>
#include <cstdint>
#include <cstdio>
#include <cstring>
#include <fcntl.h>
#include <iostream>
#include <string>
#include <sys/stat.h>
#include <unistd.h>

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

int run(int argc, char **argv) {
  if (argc == 1) {
    return run_capabilities();
  }

  if (argc != 4 || argv == nullptr || argv[1] == nullptr ||
      std::strcmp(argv[1], "--capture-metadata") != 0 || argv[2] == nullptr ||
      argv[3] == nullptr || argv[3][0] != '/') {
    return fail("arguments");
  }

  std::uint64_t maximum_bytes = 0;
  if (!parse_maximum_bytes(argv[2], maximum_bytes)) {
    return fail("arguments");
  }
  return run_capture(argv[3], maximum_bytes);
}

}  // namespace

int main(int argc, char **argv) {
  try {
    return run(argc, argv);
  } catch (...) {
    return fail("internal");
  }
}

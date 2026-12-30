#include <libraw/libraw.h>

#define main libraw_capabilities_program_main
#include "../libraw-capabilities.cpp"
#undef main

#include <array>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <initializer_list>
#include <iostream>
#include <sstream>
#include <string>
#include <unistd.h>
#include <vector>

namespace {

void check(bool condition, const char *case_name) {
  if (!condition) {
    std::fprintf(stderr, "libraw capture test failed: %s\n", case_name);
    std::abort();
  }
}

void invoke_callback(Captures &capture, int tag, int type, int declared_length,
                     std::initializer_list<unsigned char> payload) {
  if (payload.size() == 0) {
    exif_callback(&capture, tag, type, declared_length, 0, nullptr, 0);
    return;
  }

  std::vector<unsigned char> bytes(payload);
  LibRaw_buffer_datastream stream(bytes.data(), bytes.size());
  exif_callback(&capture, tag, type, declared_length, 0, &stream, 0);
}

void invoke_text(Captures &capture, int tag, const char *value) {
  const auto *begin = reinterpret_cast<const unsigned char *>(value);
  std::vector<unsigned char> bytes(begin, begin + std::strlen(value));
  LibRaw_buffer_datastream stream(bytes.data(), bytes.size());
  exif_callback(&capture, tag, 2, static_cast<int>(bytes.size()), 0, &stream, 0);
}

std::string serialize_field(const char *name, const Field &field) {
  std::ostringstream output;
  std::streambuf *const previous = std::cout.rdbuf(output.rdbuf());
  write_field(name, field);
  std::cout.rdbuf(previous);
  return output.str();
}

std::string create_temporary_file(const std::string &contents) {
  char path[] = "/tmp/libraw-capture-test-XXXXXX";
  const int descriptor = ::mkstemp(path);
  check(descriptor >= 0, "create temporary input");

  std::size_t written = 0;
  while (written < contents.size()) {
    const ssize_t count = ::write(descriptor, contents.data() + written,
                                  contents.size() - written);
    check(count > 0, "write temporary input");
    written += static_cast<std::size_t>(count);
  }
  check(::close(descriptor) == 0, "close temporary input");
  return path;
}

void test_zero_argument_json_contract() {
  std::FILE *const capture = std::tmpfile();
  check(capture != nullptr, "create capability output capture");
  const int saved_stdout = ::dup(STDOUT_FILENO);
  check(saved_stdout >= 0, "save stdout");
  check(std::fflush(stdout) == 0, "flush stdout before capture");
  check(::dup2(::fileno(capture), STDOUT_FILENO) >= 0, "capture stdout");

  char program[] = "carlina-libraw-capabilities";
  char *arguments[] = {program, nullptr};
  const int result = libraw_capabilities_program_main(1, arguments);

  check(std::fflush(stdout) == 0, "flush captured stdout");
  check(::dup2(saved_stdout, STDOUT_FILENO) >= 0, "restore stdout");
  check(::close(saved_stdout) == 0, "close saved stdout");
  check(result == 0, "zero-argument capabilities invocation");

  check(std::fseek(capture, 0, SEEK_SET) == 0, "rewind captured output");
  std::string output;
  std::array<char, 256> buffer{};
  for (;;) {
    const std::size_t count = std::fread(buffer.data(), 1, buffer.size(), capture);
    output.append(buffer.data(), count);
    if (count < buffer.size()) {
      check(std::feof(capture) != 0, "read captured output");
      break;
    }
  }
  check(std::fclose(capture) == 0, "close captured output");

  constexpr std::array<const char *, 8> prior_fields = {
      "\"version\"",      "\"version_number\"", "\"capabilities\"",
      "\"zlib\"",         "\"jpeg\"",          "\"dngsdk\"",
      "\"rawspeed\"",     "\"x3ftools\""};
  std::size_t next_position = 0;
  for (const char *field : prior_fields) {
    const std::size_t position = output.find(field, next_position);
    check(position != std::string::npos, "preserve prior capability fields");
    next_position = position + std::strlen(field);
  }

  constexpr char suffix[] =
      ",\"capture_metadata_contract\":\"libraw-exif-capture-v1\"}\n";
  check(output.size() >= sizeof(suffix) - 1 &&
            output.compare(output.size() - (sizeof(suffix) - 1),
                           sizeof(suffix) - 1, suffix) == 0,
        "append capture metadata contract");
}

void test_exact_tag_selection() {
  Captures capture;
  invoke_text(capture, 0x9003, "2024:05:06 07:08:09");
  invoke_text(capture, 0x9011, "+01:00");
  invoke_text(capture, 0x9291, "123");
  check(std::strcmp(capture.camera.datetime_original.state(), "present") == 0 &&
            capture.camera.datetime_original.value == "2024:05:06 07:08:09",
        "select unnamespaced DateTimeOriginal");
  check(std::strcmp(capture.camera.offset_original.state(), "present") == 0 &&
            capture.camera.offset_original.value == "+01:00",
        "select unnamespaced OffsetTimeOriginal");
  check(std::strcmp(capture.camera.subsecond_original.state(), "present") == 0 &&
            capture.camera.subsecond_original.value == "123",
        "select unnamespaced SubSecTimeOriginal");

  // TIFF/GPS ids and synthetic high-bit context sentinels must not alias the
  // exact unnamespaced capture ids, even when their low bits match a target.
  constexpr std::array<int, 22> ignored_tags = {
      0x0132,          // TIFF DateTime
      0x8825,          // TIFF/GPS IFD pointer
      0x0001,          // GPS LatitudeRef
      0x9004,          // DateTimeDigitized
      0x9010,          // OffsetTime
      0x9012,          // OffsetTimeDigitized
      0x9290,          // SubSecTime
      0x9292,          // SubSecTimeDigitized
      0x00209003,      // Second TIFF IFD: tag | ((ifd + 1) << 20)
      0x00209011,
      0x00209291,
      0x00039003,      // Panasonic RAW: tag | 0x30000
      0x00039011,
      0x00039291,
      0x00049003,      // Interop: tag | 0x40000
      0x00049011,
      0x00049291,
      0x00059003,      // GPS: tag | 0x50000
      0x00059011,
      0x00059291,
      0x00019003,      // Additional synthetic high-bit sentinel
      0x00029003};

  Captures ignored;
  for (const int tag : ignored_tags) {
    invoke_text(ignored, tag, "ignored");
  }
  check(std::strcmp(ignored.camera.datetime_original.state(), "absent") == 0 &&
            std::strcmp(ignored.camera.offset_original.state(), "absent") == 0 &&
            std::strcmp(ignored.camera.subsecond_original.state(), "absent") == 0,
        "ignore TIFF, GPS, digitized, and namespaced tags");
  check(ignored.first.empty(), "ignore other TIFF directories");
}

// The first directory only counts where the camera has none of its own.
void test_first_directory() {
  Captures captures;
  invoke_text(captures, 0x00109003, "2024:05:06 07:08:09");
  invoke_text(captures, 0x00109011, "+01:00");
  invoke_text(captures, 0x00109291, "123");
  check(captures.camera.empty(), "keep the first TIFF directory apart");
  check(captures.first.datetime_original.value == "2024:05:06 07:08:09" &&
            captures.first.offset_original.value == "+01:00" &&
            captures.first.subsecond_original.value == "123",
        "read the first TIFF directory");
}

void test_invalid_values() {
  Captures zero_length;
  invoke_callback(zero_length, 0x9003, 2, 0, {});
  check(std::strcmp(zero_length.camera.datetime_original.state(), "invalid") == 0,
        "reject zero length");

  Captures oversized_length;
  invoke_callback(oversized_length, 0x9003, 2, 65, {});
  check(std::strcmp(oversized_length.camera.datetime_original.state(), "invalid") ==
            0,
        "reject oversized length");

  Captures wrong_type;
  invoke_callback(wrong_type, 0x9003, 1, 1, {'x'});
  check(std::strcmp(wrong_type.camera.datetime_original.state(), "invalid") == 0,
        "reject non-ascii EXIF type");

  Captures non_ascii;
  invoke_callback(non_ascii, 0x9003, 2, 2, {'x', 0x80});
  check(std::strcmp(non_ascii.camera.datetime_original.state(), "invalid") == 0,
        "reject non-ASCII bytes");

  Captures delete_control;
  invoke_callback(delete_control, 0x9003, 2, 2, {'x', 0x7f});
  check(std::strcmp(delete_control.camera.datetime_original.state(), "invalid") ==
            0,
        "reject non-printable ASCII");

  Captures embedded_nul;
  invoke_callback(embedded_nul, 0x9003, 2, 3, {'x', 0, 'y'});
  check(std::strcmp(embedded_nul.camera.datetime_original.state(), "invalid") == 0,
        "reject embedded NUL");

  Captures truncated;
  invoke_callback(truncated, 0x9003, 2, 3, {'x', 'y'});
  check(std::strcmp(truncated.camera.datetime_original.state(), "invalid") == 0,
        "reject truncated datastream read");

  Captures trailing_nuls;
  invoke_callback(trailing_nuls, 0x9003, 2, 3, {'x', 0, 0});
  check(std::strcmp(trailing_nuls.camera.datetime_original.state(), "present") == 0 &&
            trailing_nuls.camera.datetime_original.value == "x",
        "trim trailing NUL bytes");
}

void test_duplicate_values_and_json() {
  Captures identical;
  invoke_text(identical, 0x9003, "same");
  invoke_callback(identical, 0x9003, 2, 6, {'s', 'a', 'm', 'e', 0, 0});
  check(std::strcmp(identical.camera.datetime_original.state(), "present") == 0 &&
            identical.camera.datetime_original.value == "same",
        "allow identical duplicates after NUL trimming");

  Captures conflicting;
  invoke_text(conflicting, 0x9003, "first");
  invoke_text(conflicting, 0x9003, "second");
  check(std::strcmp(conflicting.camera.datetime_original.state(), "ambiguous") == 0,
        "mark conflicting duplicates ambiguous");
  check(serialize_field("datetime_original", conflicting.camera.datetime_original)
            .find("\"value\"") == std::string::npos,
        "omit ambiguous value");

  Captures invalid_duplicate;
  invoke_text(invalid_duplicate, 0x9003, "valid");
  invoke_callback(invalid_duplicate, 0x9003, 2, 3, {'x', 0, 'y'});
  check(std::strcmp(invalid_duplicate.camera.datetime_original.state(), "invalid") ==
            0,
        "invalid duplicate cannot leave a present value");
  check(serialize_field("datetime_original",
                        invalid_duplicate.camera.datetime_original)
            .find("\"value\"") == std::string::npos,
        "omit invalid value");

  const Field absent;
  check(serialize_field("datetime_original", absent) ==
            "\"datetime_original\":{\"state\":\"absent\"}",
        "omit absent value");

  Field escaped;
  escaped.valid("quote\" slash\\");
  check(serialize_field("datetime_original", escaped) ==
            "\"datetime_original\":{\"state\":\"present\",\"value\":"
            "\"quote\\\" slash\\\\\"}",
        "escape quotes and backslashes in JSON");
}

void test_maximum_byte_bounds_and_file_preflight() {
  std::uint64_t parsed = 0;
  check(parse_maximum_bytes("1", parsed) && parsed == 1,
        "accept minimum byte bound");
  check(parse_maximum_bytes("1099511627776", parsed) &&
            parsed == kMaximumInputBytes,
        "accept one TiB byte bound");
  check(parse_maximum_bytes("0001", parsed) && parsed == 1,
        "parse decimal byte bounds");

  constexpr std::array<const char *, 8> rejected_bounds = {
      "", "0", "1099511627777", "+1", "-1", " 1", "1x",
      "18446744073709551616"};
  for (const char *bound : rejected_bounds) {
    check(!parse_maximum_bytes(bound, parsed), "reject invalid byte bound");
  }
  check(!parse_maximum_bytes(nullptr, parsed), "reject null byte bound");

  const std::string one_byte = create_temporary_file("x");
  check(preflight_file(one_byte.c_str(), 1), "accept bounded regular file");
  check(!preflight_file(one_byte.c_str(), 0), "reject zero file bound");

  const std::string two_bytes = create_temporary_file("xy");
  check(!preflight_file(two_bytes.c_str(), 1), "reject file over byte bound");

  const std::string empty = create_temporary_file("");
  check(!preflight_file(empty.c_str(), 1), "reject empty regular file");

  const std::string alias = one_byte + ".symlink";
  check(::symlink(one_byte.c_str(), alias.c_str()) == 0,
        "create symlink input alias");
  check(!preflight_file(alias.c_str(), 1), "reject symlink input");

  check(::unlink(alias.c_str()) == 0, "remove symlink input alias");
  check(::unlink(empty.c_str()) == 0, "remove empty temporary input");
  check(::unlink(two_bytes.c_str()) == 0, "remove oversized temporary input");
  check(::unlink(one_byte.c_str()) == 0, "remove regular temporary input");
}

Bytes example_jpeg(const Bytes &before) {
  Bytes jpeg{0xff, 0xd8};
  jpeg.insert(jpeg.end(), before.begin(), before.end());
  // 2000 by 3008 pixels in three colours, then the pixels.
  const Bytes rest{0xff, 0xc0, 0, 17, 8, 0x07, 0xd0, 0x0b, 0xc0, 3, 1, 0x22, 0, 2,
                   0x11, 1, 3, 0x11, 1, 0xff, 0xda, 0, 2, 1, 2, 3, 0xff, 0xd9};
  jpeg.insert(jpeg.end(), rest.begin(), rest.end());
  return jpeg;
}

bool contains(const Bytes &file, const char *text) {
  return std::search(file.begin(), file.end(), text, text + std::strlen(text)) !=
         file.end();
}

void test_camera_picture() {
  Jpeg plain;
  const Bytes file = example_jpeg({});
  check(read_jpeg(file.data(), file.size(), plain) && plain.width == 3008 &&
            plain.height == 2000 && plain.orientation == 0 && !plain.has_profile,
        "read a JPEG");
  // The camera was held upright, and says so only in the RAW file.
  check(orientation_of(plain, 5, 2014, 3039) == 8, "turn to the left");
  check(orientation_of(plain, 6, 2014, 3039) == 6, "turn to the right");
  check(orientation_of(plain, 3, 3039, 2014) == 3, "upside down");
  check(orientation_of(plain, 0, 3039, 2014) == 1, "leave it as it is");
  Jpeg turned = plain;
  std::swap(turned.width, turned.height);
  check(orientation_of(turned, 5, 2014, 3039) == 1, "already upright");
  Jpeg square = plain;
  square.width = square.height;
  check(orientation_of(square, 6, 2014, 2014) == 6, "turn a square");

  // What the JPEG says about itself counts more. Its other metadata goes.
  Bytes before;
  add_segment(before, 0xe1, orientation_block(6));
  add_segment(before, 0xe1, {'p', 'r', 'i', 'v', 'a', 't', 'e'});
  add_segment(before, 0xfe, {'n', 'o', 't', 'e'});
  const Bytes described = example_jpeg(before);
  Jpeg jpeg;
  check(read_jpeg(described.data(), described.size(), jpeg) && jpeg.orientation == 6,
        "read the orientation");
  const Bytes written = camera_picture(described.data(), described.size(), jpeg, 8, false);
  Jpeg again;
  check(read_jpeg(written.data(), written.size(), again) && again.orientation == 8 &&
            again.width == 3008 && !again.has_profile && !contains(written, "private") &&
            !contains(written, "note"),
        "write the picture");
  check(Bytes(written.begin() + static_cast<std::ptrdiff_t>(again.pixels), written.end()) ==
            Bytes(described.begin() + static_cast<std::ptrdiff_t>(jpeg.pixels), described.end()),
        "keep the pixels");

  // Adobe RGB gets a profile, unless there is one.
  const Bytes adobe = camera_picture(file.data(), file.size(), plain, 1, true);
  Jpeg coloured;
  check(read_jpeg(adobe.data(), adobe.size(), coloured) && coloured.has_profile,
        "add a profile");
  const Bytes block = adobe_rgb_block();
  const cmsHPROFILE profile = cmsOpenProfileFromMem(
      block.data() + 14, static_cast<cmsUInt32Number>(block.size() - 14));
  check(profile != nullptr && cmsGetColorSpace(profile) == cmsSigRgbData,
        "the profile can be read");
  cmsCloseProfile(profile);
  check(camera_picture(adobe.data(), adobe.size(), coloured, 1, true).size() == adobe.size(),
        "keep the profile of the camera");

  // Whatever is cut off or wrong is no picture, and nothing reads past its end.
  for (std::size_t size = 0; size < described.size() - 8; ++size) {
    const Bytes part(described.begin(), described.begin() + static_cast<std::ptrdiff_t>(size));
    Jpeg none;
    check(!read_jpeg(part.data(), part.size(), none), "refuse a part");
  }
  for (std::size_t at = 0; at < described.size(); ++at) {
    for (const unsigned char wrong : {0x00, 0x01, 0x7f, 0x80, 0xff}) {
      Bytes damaged = described;
      damaged[at] = wrong;
      Jpeg any;
      if (read_jpeg(damaged.data(), damaged.size(), any)) {
        check(any.width > 0 && any.height > 0 && any.pixels < damaged.size(),
              "stay inside a damaged JPEG");
      }
    }
  }
}

}  // namespace

int main() {
  test_camera_picture();
  test_zero_argument_json_contract();
  test_exact_tag_selection();
  test_first_directory();
  test_invalid_values();
  test_duplicate_values_and_json();
  test_maximum_byte_bounds_and_file_preflight();
  return 0;
}

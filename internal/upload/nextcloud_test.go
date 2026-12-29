package upload

import (
	"errors"
	"strings"
	"testing"
)

func TestNormalizeSourceRequest(t *testing.T) {
	t.Parallel()

	const bindingID = "019c1234-5678-7abc-8def-0123456789ab"
	request, descriptor, err := normalizeSourceRequest(CreateRequest{
		DestinationID:  " NEXTCLOUD_DAV:" + strings.ToUpper(bindingID) + " ",
		RelativeChild:  " /Trips/Café/ ",
		Filename:       " Lake.JPG ",
		DeclaredMedia:  "IMAGE/JPEG",
		IdempotencyKey: " upload-remote-1 ",
		RequestID:      " request-1 ",
		ContentLength:  123,
	}, DestinationKindNextcloudDAV)
	if err != nil {
		t.Fatalf("normalizeSourceRequest() error = %v", err)
	}
	if request.DestinationID != nextcloudDestinationID(bindingID) || request.RelativeChild != "/Trips/Café" ||
		request.Filename != "Lake.JPG" || request.DeclaredMedia != "image/jpeg" ||
		request.IdempotencyKey != "upload-remote-1" || request.RequestID != "request-1" ||
		request.ContentLength != 123 || descriptor.MIME != "image/jpeg" {
		t.Fatalf("normalized request/descriptor = %+v / %+v", request, descriptor)
	}
	extensionless, extensionlessDescriptor, err := normalizeSourceRequest(CreateRequest{
		DestinationID: nextcloudDestinationID(bindingID), RelativeChild: "/", Filename: "camera",
		DeclaredMedia: "image/jpeg", IdempotencyKey: "extensionless", ContentLength: 123,
	}, DestinationKindNextcloudDAV)
	if err != nil || extensionless.Filename != "camera" || extensionless.DeclaredMedia != "image/jpeg" || extensionlessDescriptor.Suffix != ".jpg" {
		t.Fatalf("extensionless normalized request/descriptor = %+v / %+v, %v", extensionless, extensionlessDescriptor, err)
	}
	tiff, tiffDescriptor, err := normalizeSourceRequest(CreateRequest{
		DestinationID: nextcloudDestinationID(bindingID), RelativeChild: "/", Filename: "scan.tiff",
		DeclaredMedia: "image/x-tiff", IdempotencyKey: "tiff", ContentLength: 123,
	}, DestinationKindNextcloudDAV)
	if err != nil || tiff.DeclaredMedia != "image/tiff" || tiffDescriptor.Suffix != ".tif" || tiffDescriptor.Raw {
		t.Fatalf("TIFF normalized request/descriptor = %+v / %+v, %v", tiff, tiffDescriptor, err)
	}

	valid := CreateRequest{
		DestinationID: nextcloudDestinationID(bindingID), RelativeChild: "/", Filename: "lake.jpg",
		DeclaredMedia: "image/jpeg", IdempotencyKey: "key", ContentLength: 3,
	}
	for _, mutate := range []func(*CreateRequest){
		func(value *CreateRequest) { value.ContentLength = 0 },
		func(value *CreateRequest) { value.DestinationID = managedDestinationID(bindingID) },
		func(value *CreateRequest) { value.RelativeChild = "/../escape" },
		func(value *CreateRequest) { value.Filename = "folder/lake.jpg" },
		func(value *CreateRequest) { value.Filename = "lake.exe" },
		func(value *CreateRequest) { value.IdempotencyKey = "bad\nkey" },
		func(value *CreateRequest) { value.RequestID = "bad\nrequest" },
	} {
		candidate := valid
		mutate(&candidate)
		if _, _, err := normalizeSourceRequest(candidate, DestinationKindNextcloudDAV); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("normalizeSourceRequest(%+v) error = %v, want ErrInvalidInput", candidate, err)
		}
	}
}

func nextcloudDestinationID(bindingID string) string {
	return DestinationKindNextcloudDAV + ":" + bindingID
}

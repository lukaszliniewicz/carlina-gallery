package mapruntime

import (
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
)

func TestDocumentDigestAndValidationAreCanonical(t *testing.T) {
	disabled, err := DocumentDigest(DocumentInput{Profile: ProfileDisabled})
	if err != nil || !validDigest(disabled) {
		t.Fatalf("disabled digest = %q, %v", disabled, err)
	}
	config := &config.OpenVectorMapConfig{StylePath: "/maps/open/style.json", Attribution: "Open map", Center: [2]float64{19.5, 50.1}, InitialZoom: 5}
	first, err := DocumentDigest(DocumentInput{Profile: ProfileOpenVector, OpenVector: config})
	if err != nil || !validDigest(first) {
		t.Fatalf("open-vector digest = %q, %v", first, err)
	}
	second, err := DocumentDigest(DocumentInput{Profile: ProfileOpenVector, OpenVector: cloneOpenVector(config)})
	if err != nil || first != second {
		t.Fatalf("document digest was not canonical: %q, %q, %v", first, second, err)
	}
	scope := ValidatorScopeDigest("same-origin", "/maps/open/style.json")
	observation, err := ValidationDigest(first, scope, "succeeded")
	if err != nil || !validDigest(observation) {
		t.Fatalf("validation digest = %q, %v", observation, err)
	}
	if _, err := ValidationDigest(first, scope, "unknown"); err != ErrInvalidInput {
		t.Fatalf("invalid validation state error = %v, want ErrInvalidInput", err)
	}
}

func TestDocumentInputSharesOpenVectorValidation(t *testing.T) {
	bad := &config.OpenVectorMapConfig{StylePath: "https://outside.example/style.json", Attribution: "Open map", Center: [2]float64{19.5, 50.1}, InitialZoom: 5}
	if _, err := DocumentDigest(DocumentInput{Profile: ProfileOpenVector, OpenVector: bad}); err != ErrInvalidInput {
		t.Fatalf("outside style path error = %v, want ErrInvalidInput", err)
	}
	if _, err := DocumentDigest(DocumentInput{Profile: ProfileDisabled, OpenVector: bad}); err != ErrInvalidInput {
		t.Fatalf("disabled/open-vector mixture error = %v, want ErrInvalidInput", err)
	}
}

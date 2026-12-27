package source

import (
	"errors"
	"testing"
	"time"
)

func TestRevalidateDAVMaterializationModifiedAt(t *testing.T) {
	t.Parallel()

	instant := time.Date(2024, time.February, 29, 23, 59, 59, 0, time.FixedZone("inventory", 2*60*60))
	equalUTC := instant.UTC()
	different := equalUTC.Add(time.Second)

	tests := []struct {
		name     string
		target   *time.Time
		response *time.Time
		wantNil  bool
		wantErr  error
	}{
		{name: "equal after UTC normalization", target: &instant, response: &equalUTC},
		{name: "both absent", wantNil: true},
		{name: "different instants", target: &instant, response: &different, wantErr: ErrChanged},
		{name: "target present response absent", target: &instant, wantErr: ErrChanged},
		{name: "target absent response present", response: &instant, wantErr: ErrChanged},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := revalidateDAVMaterializationModifiedAt(test.target, test.response)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("revalidateDAVMaterializationModifiedAt() error = %v; want %v", err, test.wantErr)
			}
			if test.wantErr != nil {
				if got != nil {
					t.Fatalf("revalidateDAVMaterializationModifiedAt() = %v on error; want nil", got)
				}
				return
			}
			if test.wantNil {
				if got != nil {
					t.Fatalf("revalidateDAVMaterializationModifiedAt() = %v; want nil", got)
				}
				return
			}
			if got == nil || got == test.target || got.Location() != time.UTC || !got.Equal(equalUTC) {
				t.Fatalf("revalidateDAVMaterializationModifiedAt() = %v; want detached UTC %v", got, equalUTC)
			}
		})
	}
}

package identity

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

const argon2Version = 19

// Argon2Parameters are encoded into every PHC password hash. Memory is KiB.
type Argon2Parameters struct {
	Memory      uint32
	Iterations  uint32
	Parallelism uint8
	SaltLength  uint32
	KeyLength   uint32
}

func DefaultArgon2Parameters() Argon2Parameters {
	return Argon2Parameters{
		Memory: 64 * 1024, Iterations: 3, Parallelism: 1,
		SaltLength: 16, KeyLength: 32,
	}
}

// PasswordHasher permits a deliberately small test double while production
// uses Argon2idHasher.
type PasswordHasher interface {
	Hash([]byte) (string, error)
	Verify([]byte, string) (bool, error)
}

type Argon2idHasher struct {
	parameters Argon2Parameters
}

func NewArgon2idHasher(parameters Argon2Parameters) (Argon2idHasher, error) {
	if err := validateArgon2Parameters(parameters); err != nil {
		return Argon2idHasher{}, err
	}
	return Argon2idHasher{parameters: parameters}, nil
}

func (hasher Argon2idHasher) Hash(password []byte) (string, error) {
	if err := ValidatePassword(password); err != nil {
		return "", err
	}
	salt := make([]byte, hasher.parameters.SaltLength)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate password salt: %w", err)
	}
	key := argon2.IDKey(password, salt, hasher.parameters.Iterations, hasher.parameters.Memory,
		hasher.parameters.Parallelism, hasher.parameters.KeyLength)
	encoding := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2Version, hasher.parameters.Memory, hasher.parameters.Iterations, hasher.parameters.Parallelism,
		encoding.EncodeToString(salt), encoding.EncodeToString(key)), nil
}

func (hasher Argon2idHasher) Verify(password []byte, encoded string) (bool, error) {
	parameters, salt, expected, err := parseArgon2Hash(encoded)
	if err != nil {
		return false, err
	}
	actual := argon2.IDKey(password, salt, parameters.Iterations, parameters.Memory,
		parameters.Parallelism, uint32(len(expected)))
	return subtle.ConstantTimeCompare(actual, expected) == 1, nil
}

// ValidatePassword applies only bounded transport/storage rules. Carlina does
// not silently normalize Unicode passwords because that can change an
// existing user's secret.
func ValidatePassword(password []byte) error {
	if len(password) < 12 || len(password) > 1024 {
		return fmt.Errorf("%w: password must contain 12 to 1024 UTF-8 bytes", ErrInvalidInput)
	}
	if !utf8.Valid(password) {
		return fmt.Errorf("%w: password must be valid UTF-8", ErrInvalidInput)
	}
	return nil
}

func validateArgon2Parameters(parameters Argon2Parameters) error {
	if parameters.Memory < 19*1024 || parameters.Memory > 256*1024 {
		return fmt.Errorf("Argon2id memory must be between 19456 and 262144 KiB")
	}
	if parameters.Iterations < 1 || parameters.Iterations > 10 {
		return fmt.Errorf("Argon2id iterations must be between 1 and 10")
	}
	if parameters.Parallelism < 1 || parameters.Parallelism > 16 {
		return fmt.Errorf("Argon2id parallelism must be between 1 and 16")
	}
	if parameters.SaltLength < 16 || parameters.SaltLength > 64 {
		return fmt.Errorf("Argon2id salt length must be between 16 and 64 bytes")
	}
	if parameters.KeyLength < 16 || parameters.KeyLength > 64 {
		return fmt.Errorf("Argon2id key length must be between 16 and 64 bytes")
	}
	return nil
}

func parseArgon2Hash(encoded string) (Argon2Parameters, []byte, []byte, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != "v=19" {
		return Argon2Parameters{}, nil, nil, fmt.Errorf("invalid Argon2id PHC string")
	}
	var parameters Argon2Parameters
	fields := strings.Split(parts[3], ",")
	if len(fields) != 3 {
		return Argon2Parameters{}, nil, nil, fmt.Errorf("invalid Argon2id parameters")
	}
	for index, field := range fields {
		pair := strings.SplitN(field, "=", 2)
		if len(pair) != 2 || pair[0] != []string{"m", "t", "p"}[index] {
			return Argon2Parameters{}, nil, nil, fmt.Errorf("invalid Argon2id parameters")
		}
		value, err := strconv.ParseUint(pair[1], 10, 32)
		if err != nil {
			return Argon2Parameters{}, nil, nil, fmt.Errorf("invalid Argon2id parameters")
		}
		switch index {
		case 0:
			parameters.Memory = uint32(value)
		case 1:
			parameters.Iterations = uint32(value)
		case 2:
			if value > 255 {
				return Argon2Parameters{}, nil, nil, fmt.Errorf("invalid Argon2id parallelism")
			}
			parameters.Parallelism = uint8(value)
		}
	}
	encoding := base64.RawStdEncoding
	salt, err := encoding.DecodeString(parts[4])
	if err != nil {
		return Argon2Parameters{}, nil, nil, fmt.Errorf("invalid Argon2id salt")
	}
	expected, err := encoding.DecodeString(parts[5])
	if err != nil {
		return Argon2Parameters{}, nil, nil, fmt.Errorf("invalid Argon2id key")
	}
	parameters.SaltLength = uint32(len(salt))
	parameters.KeyLength = uint32(len(expected))
	if err := validateArgon2Parameters(parameters); err != nil {
		return Argon2Parameters{}, nil, nil, fmt.Errorf("invalid Argon2id parameters: %w", err)
	}
	return parameters, salt, expected, nil
}

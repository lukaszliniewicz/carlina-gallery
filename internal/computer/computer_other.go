//go:build !linux

package computer

import "errors"

func (*Computer) measure(string) error {
	return errors.New("the gallery only knows this about a computer with Linux")
}

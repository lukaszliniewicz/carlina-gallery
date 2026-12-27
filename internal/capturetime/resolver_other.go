//go:build !linux

package capturetime

// NewProductionResolver fails closed off Linux because this release pins its
// production tzdata authority to the Linux system zoneinfo tree. PureResolver
// remains available for injected tests on every Go platform.
func NewProductionResolver() (Resolver, error) {
	return nil, ErrTZDataUnavailable
}

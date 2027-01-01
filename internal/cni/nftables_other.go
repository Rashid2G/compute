//go:build !linux

package cni

type unsupportedFirewall struct{}

func newPlatformFirewall() (Firewall, error) {
	return unsupportedFirewall{}, nil
}

func (unsupportedFirewall) Apply(PolicyState) error {
	return ErrUnsupportedPlatform
}

func (unsupportedFirewall) FlushTable() error {
	return ErrUnsupportedPlatform
}

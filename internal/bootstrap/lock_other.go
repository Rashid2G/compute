//go:build !linux

package bootstrap

func lockImagesDir(_ string) (func(), error) {
	return func() {}, nil
}

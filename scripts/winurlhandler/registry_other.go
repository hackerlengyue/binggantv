//go:build !windows

package winurlhandler

import "errors"

var errUnsupported = errors.New("URL scheme registry handling is only available on Windows")

type systemStore struct{}

func (systemStore) read(string, string) (registryValue, bool, error) {
	return registryValue{}, false, errUnsupported
}

func (systemStore) write(string, string, registryValue) error { return errUnsupported }

func (systemStore) remove(string, string) error { return errUnsupported }

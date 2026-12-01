//go:build ios

package registry

import (
	"errors"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// The iOS library carries no transport that needs the person's account of a
// third-party service: the App Store app never signs in to one, keeps no
// session of one and sends none anywhere (App Store Review Guideline 5.1.1).
// transport/mailru and transport/oneme are therefore not linked on iOS.

func newMailru(url string, base transport.TransportConfig) (transport.Transport, error) {
	return nil, errors.New("mailru: транспорт в этой сборке не поддерживается")
}

func newOneMe(isExit bool, token, uid string, base transport.TransportConfig) (transport.Transport, error) {
	return nil, errors.New("oneme: транспорт в этой сборке не поддерживается")
}

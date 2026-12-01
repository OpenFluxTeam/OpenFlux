//go:build !ios

package registry

import (
	"strconv"

	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/mailru"
	"github.com/p1neappleXpress/OpenFlux/transport/oneme"
)

// The carriers that work only as a signed-in user of the service: Mail.ru
// opens a document for an account only, MAX takes an account's token. The iOS
// library is built without them (signed_in_ios.go).

func newMailru(url string, base transport.TransportConfig) (transport.Transport, error) {
	return mailru.NewMailruDocsTransport(url, base), nil
}

func newOneMe(isExit bool, token, uid string, base transport.TransportConfig) (transport.Transport, error) {
	id, _ := strconv.ParseInt(uid, 10, 64)
	return oneme.NewOneMeTransport(isExit, token, id, base), nil
}

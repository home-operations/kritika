package install

import (
	_ "embed"
	"sync"

	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

// trustedRootJSON is Sigstore's public-good trusted root, which
// scripts/trustedroot fetches from Sigstore's TUF repository: what a
// Sigstore bundle is verified against, offline.
//
//go:embed trusted_root.json
var trustedRootJSON []byte

// SigstoreVerifier verifies a Sigstore bundle against the trusted root: its
// certificate's transparency, its entry in the transparency log, and a
// timestamp of the signing.
var SigstoreVerifier = sync.OnceValues(func() (*verify.Verifier, error) {
	tr, err := root.NewTrustedRootFromJSON(trustedRootJSON)
	if err != nil {
		return nil, err
	}
	return verify.NewVerifier(tr, verify.WithSignedCertificateTimestamps(1), verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1))
})

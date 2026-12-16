// SPDX-License-Identifier: AGPL-3.0-or-later

package dpoptest

import (
	"crypto/ecdsa"
	"math/big"
	"net/http/httptest"
	"testing"
	"time"
)

func TestErrorsArePassedOn(t *testing.T) {
	k, err := NewKey(ES256)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.ProofWith(func(h map[string]any) { h["x"] = func() {} }, map[string]any{}); err == nil {
		t.Error("header that is no JSON signed")
	}
	if _, err := k.ProofWith(nil, map[string]any{"x": func() {}}); err == nil {
		t.Error("claims that are no JSON signed")
	}
	// Go refuses to sign with a zero scalar; only the deprecated field D can build such a key.
	//lint:ignore SA1019 the test needs a key that ecdsa.Sign rejects
	broken := &Key{alg: ES256, ec: &ecdsa.PrivateKey{PublicKey: k.ec.PublicKey, D: big.NewInt(0)}}
	if _, err := broken.Proof(Claims{Method: "POST", URL: "https://hm.test/", IssuedAt: time.Unix(0, 0)}); err == nil {
		t.Error("signed with a zero scalar")
	}
	if _, err := (Transport{Key: broken, Token: "t"}).RoundTrip(httptest.NewRequest("GET", "https://hm.test/mcp", nil)); err == nil {
		t.Error("request sent without a proof")
	}
}

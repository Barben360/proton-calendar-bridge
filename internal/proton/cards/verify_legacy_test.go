package cards

import (
	"testing"

	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

func TestVerifyTakesTheFormOlderProtonClientsSigned(t *testing.T) {
	ring := func() *crypto.KeyRing {
		k, err := crypto.GenerateKey("a", "a@example.com", "x25519", 0)
		if err != nil {
			t.Fatal(err)
		}
		kr, err := crypto.NewKeyRing(k)
		if err != nil {
			t.Fatal(err)
		}
		return kr
	}
	kr, other := ring(), ring()
	sign := func(m *crypto.PlainMessage) string {
		sig, err := kr.SignDetached(m)
		if err != nil {
			t.Fatal(err)
		}
		armored, err := sig.GetArmored()
		if err != nil {
			t.Fatal(err)
		}
		return armored
	}
	const stored = "BEGIN:VEVENT\r\nSUMMARY:School \r\nDESCRIPTION:a long \r\n line\t\r\nEND:VEVENT"
	const signed = "BEGIN:VEVENT\nSUMMARY:School\nDESCRIPTION:a long\n line\nEND:VEVENT"
	legacy := sign(crypto.NewPlainMessageFromString(signed)) // text mode, stripped
	exact := sign(crypto.NewPlainMessage([]byte(stored)))    // what clients do now
	for name, c := range map[string]struct {
		text, sig string
		kr        *crypto.KeyRing
		want      bool
	}{
		"legacy signature, stored with spaces":  {stored, legacy, kr, true},
		"legacy signature, stored with LF":      {signed, legacy, kr, true},
		"exact signature":                       {stored, exact, kr, true},
		"another key":                           {stored, legacy, other, false},
		"a changed word":                        {"BEGIN:VEVENT\r\nSUMMARY:Schoon \r\nDESCRIPTION:a long \r\n line\t\r\nEND:VEVENT", legacy, kr, false},
		"a space inside a line":                 {"BEGIN:VEVENT\r\nSUMMARY:Sch ool \r\nDESCRIPTION:a long \r\n line\t\r\nEND:VEVENT", legacy, kr, false},
		"a leading space (joins two lines)":     {"BEGIN:VEVENT\r\n SUMMARY:School \r\nDESCRIPTION:a long \r\n line\t\r\nEND:VEVENT", legacy, kr, false},
		"spaces stripped from an exact signing": {signed, exact, kr, false},
	} {
		if got := verify([]byte(c.text), c.sig, c.kr); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

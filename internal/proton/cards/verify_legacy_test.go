package cards

import (
	"slices"
	"testing"

	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

func TestVerifyTakesTheTextProtonAndroidSigns(t *testing.T) {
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
	const signed = "BEGIN:VEVENT\nSUMMARY:School\nDESCRIPTION:a long\n line\nEND:VEVENT"
	const stored = "BEGIN:VEVENT\r\nSUMMARY:School \r\nDESCRIPTION:a long \r\n line\r\nEND:VEVENT"
	const storedBareLF = "BEGIN:VEVENT\nSUMMARY:School \nDESCRIPTION:a long \n line\nEND:VEVENT"
	android := sign(crypto.NewPlainMessageFromString(signed)) // text mode, as the Android app signs
	exact := sign(crypto.NewPlainMessage([]byte(stored)))     // the exact bytes
	type want struct{ exact, android bool }
	for name, c := range map[string]struct {
		text, sig string
		kr        *crypto.KeyRing
		want      want
	}{
		"exact signature":                           {stored, exact, kr, want{exact: true}},
		"android signature, space before CRLF":      {stored, android, kr, want{android: true}},
		"android signature, space before bare LF":   {storedBareLF, android, kr, want{android: true}},
		"android signature, tab before CRLF":        {"BEGIN:VEVENT\r\nSUMMARY:School\t\r\nDESCRIPTION:a long \r\n line\r\nEND:VEVENT", android, kr, want{android: true}},
		"android signature, two spaces before CRLF": {"BEGIN:VEVENT\r\nSUMMARY:School  \r\nDESCRIPTION:a long \r\n line\r\nEND:VEVENT", android, kr, want{android: true}},
		"a second CR before the CRLF":               {"BEGIN:VEVENT\r\nSUMMARY:School\r\r\nDESCRIPTION:a long \r\n line\r\nEND:VEVENT", android, kr, want{}},
		"another key":                               {stored, android, other, want{}},
		"a changed word":                            {"BEGIN:VEVENT\r\nSUMMARY:Schoon \r\nDESCRIPTION:a long \r\n line\r\nEND:VEVENT", android, kr, want{}},
		"a space inside a line":                     {"BEGIN:VEVENT\r\nSUMMARY:Sch ool \r\nDESCRIPTION:a long \r\n line\r\nEND:VEVENT", android, kr, want{}},
		"a leading space (joins two lines)":         {"BEGIN:VEVENT\r\n SUMMARY:School \r\nDESCRIPTION:a long \r\n line\r\nEND:VEVENT", android, kr, want{}},
		"white space at the end of the text":        {"BEGIN:VEVENT\nSUMMARY:School\nDESCRIPTION:a long\n line\nEND:VEVENT ", android, kr, want{}},
		"spaces stripped from an exact signing":     {signed, exact, kr, want{}},
	} {
		gotExact, gotAndroid := verify([]byte(c.text), c.sig, c.kr)
		if gotExact != c.want.exact || gotAndroid != c.want.android {
			t.Errorf("%s: exact %v android %v, want exact %v android %v", name, gotExact, gotAndroid, c.want.exact, c.want.android)
		}
	}
}

func TestVerifyAndroidOnlyAfterAMismatch(t *testing.T) {
	k, err := crypto.GenerateKey("a", "a@example.com", "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	kr, err := crypto.NewKeyRing(k)
	if err != nil {
		t.Fatal(err)
	}
	// Signed as it is stored, trailing space included: the exact form
	// verifies, and the trimmed form must not count too.
	const stored = "A:x \r\nB:y\r\n"
	sig, err := kr.SignDetached(crypto.NewPlainMessage([]byte(stored)))
	if err != nil {
		t.Fatal(err)
	}
	armored, err := sig.GetArmored()
	if err != nil {
		t.Fatal(err)
	}
	if exact, android := verify([]byte(stored), armored, kr); !exact || android {
		t.Errorf("exact signature: exact %v android %v, want exact true, android false", exact, android)
	}
	if exact, android := verify([]byte(stored), armored, nil); exact || android {
		t.Errorf("no key: exact %v android %v, want both false", exact, android)
	}
	if exact, android := verify([]byte(stored), "", kr); exact || android {
		t.Errorf("no signature: exact %v android %v, want both false", exact, android)
	}
}

// A binary signature covers exact bytes, so no added space, tab, LF or
// trailing white space gets it accepted: none of them ever reaches the
// trimmed retry.
func TestVerifyBinarySignatureIsNeverRetried(t *testing.T) {
	k, err := crypto.GenerateKey("a", "a@example.com", "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	kr, err := crypto.NewKeyRing(k)
	if err != nil {
		t.Fatal(err)
	}
	const clean = "A:x\r\nB:y\r\n"
	sig, err := kr.SignDetached(crypto.NewPlainMessage([]byte(clean)))
	if err != nil {
		t.Fatal(err)
	}
	armored, err := sig.GetArmored()
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"a space before CRLF":       "A:x \r\nB:y\r\n",
		"a tab before CRLF":         "A:x\t\r\nB:y\r\n",
		"a bare LF for CRLF":        "A:x\nB:y\n",
		"a space before a bare LF":  "A:x \nB:y\r\n",
		"trailing space at the end": "A:x\r\nB:y\r\n ",
		"trailing tab at the end":   "A:x\r\nB:y\r\n\t",
		"a trailing LF added":       "A:x\r\nB:y\r\n\n",
	} {
		if exact, android := verify([]byte(text), armored, kr); exact || android {
			t.Errorf("%s: exact %v android %v, want both false", name, exact, android)
		}
	}
	if exact, android := verify([]byte(clean), armored, kr); !exact || android {
		t.Errorf("the clean text: exact %v android %v, want exact true", exact, android)
	}
}

// The trimmed retry needs valid UTF-8: the same text-mode signature over
// bytes that are not UTF-8 is not retried, even though the spacing matches.
func TestVerifyAndroidNeedsUTF8(t *testing.T) {
	k, err := crypto.GenerateKey("a", "a@example.com", "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	kr, err := crypto.NewKeyRing(k)
	if err != nil {
		t.Fatal(err)
	}
	const signed = "SUMMARY:\xff\nEND:VEVENT"
	sig, err := kr.SignDetached(crypto.NewPlainMessageFromString(signed))
	if err != nil {
		t.Fatal(err)
	}
	armored, err := sig.GetArmored()
	if err != nil {
		t.Fatal(err)
	}
	if exact, android := verify([]byte("SUMMARY:\xff \nEND:VEVENT"), armored, kr); exact || android {
		t.Errorf("non-UTF-8 text: exact %v android %v, want both false", exact, android)
	}
}

// The retry is for a lone text-mode signature: the library checks whichever
// packet names a key of ours, so a stranger's text-mode packet beside our
// binary one must not open it.
func TestVerifyRetriesALoneSignatureOnly(t *testing.T) {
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
	sign := func(kr *crypto.KeyRing, m *crypto.PlainMessage) []byte {
		sig, err := kr.SignDetached(m)
		if err != nil {
			t.Fatal(err)
		}
		return sig.Data
	}
	ours, stranger := ring(), ring()
	const clean, stored = "A:x\r\nB:y\r\n", "A:x \r\nB:y\r\n"
	binary := sign(ours, crypto.NewPlainMessage([]byte(clean)))
	text := sign(ours, crypto.NewPlainMessageFromString(clean))
	junk := sign(stranger, crypto.NewPlainMessageFromString("junk"))
	for _, c := range []struct {
		name    string
		packets []byte
		want    bool
	}{
		{"our text-mode signature", text, true},
		{"a stranger's text-mode packet before our binary one", slices.Concat(junk, binary), false},
		{"a stranger's text-mode packet after our binary one", slices.Concat(binary, junk), false},
		{"two text-mode packets", slices.Concat(junk, text), false},
	} {
		armored, err := crypto.NewPGPSignature(c.packets).GetArmored()
		if err != nil {
			t.Fatal(err)
		}
		if exact, android := verify([]byte(stored), armored, ours); exact || android != c.want {
			t.Errorf("%s: exact %v android %v, want false, %v", c.name, exact, android, c.want)
		}
	}
}

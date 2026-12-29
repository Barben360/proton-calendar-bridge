package cards

import (
	"bytes"

	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

// verify reports whether armoredSig is a valid detached signature of text by
// a key of kr (nil kr: not ours, so not verifiable). The signature covers
// the plaintext, binary or text mode alike: the exact bytes are checked, and
// only when they fail, the form older Proton clients signed (legacyText), as
// Proton's web client does. Time is not checked (verifyTime 0): an old event
// signed with a key since expired still verifies.
func verify(text []byte, armoredSig string, kr *crypto.KeyRing) bool {
	if kr == nil || armoredSig == "" {
		return false
	}
	sig, err := crypto.NewPGPSignatureFromArmored(armoredSig)
	if err != nil {
		return false
	}
	if kr.VerifyDetached(crypto.NewPlainMessage(text), sig, 0) == nil {
		return true
	}
	legacy := legacyText(text)
	return !bytes.Equal(legacy, text) && kr.VerifyDetached(crypto.NewPlainMessage(legacy), sig, 0) == nil
}

// legacyText is text as older Proton clients signed it: no spaces, tabs or
// carriage returns at the end of a line, and CRLF between lines. Only white
// space at line ends differs, so nothing else can pass for the signed text.
func legacyText(text []byte) []byte {
	lines := bytes.Split(text, []byte("\n"))
	for i, l := range lines {
		lines[i] = bytes.TrimRight(l, " \t\r")
	}
	return bytes.Join(lines, []byte("\r\n"))
}

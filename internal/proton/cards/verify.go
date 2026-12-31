package cards

import (
	"bytes"
	"unicode/utf8"

	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

// verify reports how armoredSig checks out over text with a key of kr (nil
// kr: not ours, so not verifiable). exact: it verifies over the exact bytes.
// android: it does not, but it is a text-mode signature that verifies once
// the trailing white space at line ends is removed (androidText), and the
// text is valid UTF-8. Proton's Android app (up to at least 2.34.2) signs
// that trimmed text and stores the event untrimmed. Only a text-mode
// signature gets that retry: a binary one covers exact bytes, so it never
// does. The retry runs only after a mismatch, so the two never both hold.
// Time is not checked (verifyTime 0): an old event signed with a key since
// expired still verifies.
func verify(text []byte, armoredSig string, kr *crypto.KeyRing) (exact, android bool) {
	if kr == nil || armoredSig == "" {
		return false, false
	}
	sig, err := crypto.NewPGPSignatureFromArmored(armoredSig)
	if err != nil {
		return false, false
	}
	if kr.VerifyDetached(crypto.NewPlainMessage(text), sig, 0) == nil {
		return true, false
	}
	if !textMode(sig.Data) || !utf8.Valid(text) {
		return false, false
	}
	trimmed := androidText(text)
	if bytes.Equal(trimmed, text) {
		return false, false
	}
	return false, kr.VerifyDetached(crypto.NewPlainMessageFromString(string(trimmed)), sig, 0) == nil
}

// textMode reports whether the signature packet in data is a text-mode one.
func textMode(data []byte) bool {
	p, err := packet.Read(bytes.NewReader(data))
	if err != nil {
		return false
	}
	s, ok := p.(*packet.Signature)
	return ok && s.SigType == packet.SigTypeText
}

// androidText is text as Proton's Android app signs it: every space, tab and
// carriage return directly before a line end (a CRLF or a bare LF) removed.
// Nothing else changes: a word, a space inside a line, a leading space, a
// trailing white space at the end of the text, or a bare CR that does not
// end a line still differs, so none of them can pass. The line ends
// themselves stay as they are, since a text-mode signature canonicalises
// them.
func androidText(text []byte) []byte {
	out := make([]byte, 0, len(text))
	for i := 0; i < len(text); {
		j := i
		for j < len(text) && isLineEndSpace(text[j]) {
			j++
		}
		if j > i && j < len(text) && text[j] == '\n' {
			i = j // drop the white space before this line end
			continue
		}
		out = append(out, text[i])
		i++
	}
	return out
}

// isLineEndSpace reports whether c is white space the Android app trims at a
// line end.
func isLineEndSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r'
}

package cards

import (
	"bytes"
	"errors"
	"io"
	"unicode/utf8"

	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

// verify reports how armoredSig checks out over text with a key of kr (nil
// kr: not ours, so not verifiable). exact: it verifies over the text as it is
// stored (a text-mode signature takes a CRLF and a bare LF alike). android:
// it does not, but it is a lone text-mode signature that verifies once the
// spaces and tabs at line ends are removed (androidText), and the text is
// valid UTF-8. Proton's Android app (up to at least 2.34.2) signs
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

// textMode reports whether data holds one signature packet and it is a
// text-mode one. With a second packet the answer would be about the first,
// while the library checks whichever one names a key of the ring: a binary
// signature of ours behind a stranger's text-mode one would get the retry.
func textMode(data []byte) bool {
	packets := packet.NewReader(bytes.NewReader(data))
	p, err := packets.Next()
	if err != nil {
		return false
	}
	s, ok := p.(*packet.Signature)
	if !ok || s.SigType != packet.SigTypeText {
		return false
	}
	_, err = packets.Next()
	return errors.Is(err, io.EOF)
}

// androidText is text as Proton's Android app signs it: the spaces and tabs
// directly before a line end (a CRLF or a bare LF) removed, as ProtonCore's
// trimLinesEnd does. Nothing else changes, so a word, a space inside or at
// the start of a line, a bare CR, or white space after the last line end
// still differs and does not pass.
func androidText(text []byte) []byte {
	lines := bytes.SplitAfter(text, []byte("\n"))
	out := make([]byte, 0, len(text))
	for _, l := range lines {
		end := len(l)
		switch {
		case bytes.HasSuffix(l, []byte("\r\n")):
			end -= 2
		case bytes.HasSuffix(l, []byte("\n")):
			end--
		default: // no line end: nothing to trim
			out = append(out, l...)
			continue
		}
		out = append(out, bytes.TrimRight(l[:end], " \t")...)
		out = append(out, l[end:]...)
	}
	return out
}

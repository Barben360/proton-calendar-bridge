package cli_test

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/shellquote"
)

// keyFile writes the armored key of a fresh key to a temp file and returns
// its path; private writes the private armor (which pcb must refuse).
func keyFile(t *testing.T, email string, private bool) string {
	t.Helper()
	k, err := crypto.GenerateKey("Member", email, "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	var armored string
	if private {
		armored, err = k.Armor()
	} else {
		armored, err = k.GetArmoredPublicKey()
	}
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "key.asc")
	if err := os.WriteFile(path, []byte(armored), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// trustList runs pcb trust list --json and returns the members.
func trustList(t *testing.T, r *rig) []service.TrustedMemberView {
	t.Helper()
	r.want(exitcode.OK, "trust", "list", "--json")
	var data struct {
		Members []service.TrustedMemberView `json:"members"`
	}
	mustUnmarshal(t, r.envelope().Data, &data)
	return data.Members
}

// The trust list is local configuration: the commands work signed out, and
// the list survives the logout (a change takes effect at the next sign-in).
func TestTrustCommandsWorkSignedOut(t *testing.T) {
	t.Parallel()
	r := accountsRig(t)
	loginAs(t, r, userA, exitcode.OK)
	r.want(exitcode.OK, "trust", "add", "bob@example.org", "--key-file", keyFile(t, "bob@example.org", false))
	r.want(exitcode.OK, "logout")
	if list := trustList(t, r); len(list) != 1 || list[0].Email != "bob@example.org" {
		t.Fatalf("trust list signed out = %+v, want bob (the list survives the logout)", list)
	}
	r.want(exitcode.OK, "trust", "remove", "bob@example.org")
	if list := trustList(t, r); len(list) != 0 {
		t.Errorf("trust list after a signed-out remove = %+v, want none", list)
	}
	r.want(exitcode.OK, "trust", "add", "ann@example.org", "--key-file", keyFile(t, "ann@example.org", false))
	if list := trustList(t, r); len(list) != 1 || list[0].Email != "ann@example.org" {
		t.Errorf("trust list after a signed-out add = %+v, want ann", list)
	}
}

func TestTrustAddListRemoveOffline(t *testing.T) {
	t.Parallel()
	r := accountsRig(t)
	loginAs(t, r, userA, exitcode.OK)
	pub := keyFile(t, "bob@example.org", false)

	// add: the text names the member, the fingerprint to check and when the
	// change takes effect; the email is canonicalized lower case.
	r.want(exitcode.OK, "trust", "add", "Bob@Example.ORG", "--key-file", pub)
	for _, want := range []string{"bob@example.org", "fingerprint", "next sign-in"} {
		if !strings.Contains(r.out.String(), want) {
			t.Errorf("trust add text misses %q:\n%s", want, r.out.String())
		}
	}
	list := trustList(t, r)
	if len(list) != 1 || list[0].Email != "bob@example.org" || list[0].Fingerprint == "" || list[0].Added.IsZero() {
		t.Fatalf("trust list = %+v, want one member with a fingerprint", list)
	}
	first := list[0].Fingerprint

	// re-adding the same address replaces the key, not the list.
	pub2 := keyFile(t, "bob@example.org", false)
	r.want(exitcode.OK, "trust", "add", "bob@example.org", "--key-file", pub2)
	list = trustList(t, r)
	if len(list) != 1 || list[0].Fingerprint == first {
		t.Errorf("re-add: list = %+v, want one member with a new fingerprint", list)
	}

	// a second member sorts by email.
	r.want(exitcode.OK, "trust", "add", "ann@example.org", "--key-file", keyFile(t, "ann@example.org", false))
	list = trustList(t, r)
	if len(list) != 2 || list[0].Email != "ann@example.org" || list[1].Email != "bob@example.org" {
		t.Errorf("trust list = %+v, want ann then bob", list)
	}

	// remove, then the list is empty and a second remove is a usage error.
	r.want(exitcode.OK, "trust", "remove", "bob@example.org")
	if list := trustList(t, r); len(list) != 1 || list[0].Email != "ann@example.org" {
		t.Errorf("after remove: %+v", list)
	}
	r.want(exitcode.Usage, "trust", "remove", "bob@example.org")
	r.want(exitcode.OK, "trust", "remove", "ann@example.org")
	if list := trustList(t, r); len(list) != 0 {
		t.Errorf("after removing both: %+v", list)
	}
}

func TestTrustAddRefusesBadInput(t *testing.T) {
	t.Parallel()
	r := accountsRig(t)
	loginAs(t, r, userA, exitcode.OK)
	// a private key, garbage, a missing file, a bad email, no --key-file.
	r.want(exitcode.Usage, "trust", "add", "bob@example.org", "--key-file", keyFile(t, "bob@example.org", true))
	// a file holding two keys: gopenpgp reads the first armor block only, so
	// pcb counts the blocks and refuses.
	k1, err := os.ReadFile(keyFile(t, "bob@example.org", false))
	if err != nil {
		t.Fatal(err)
	}
	k2, err := os.ReadFile(keyFile(t, "ann@example.org", false))
	if err != nil {
		t.Fatal(err)
	}
	r.want(exitcode.Usage, "trust", "add", "bob@example.org", "--key-file", writeTemp(t, string(k1)+string(k2)))
	r.want(exitcode.Usage, "trust", "add", "bob@example.org", "--key-file", writeTemp(t, "not a key"))
	r.want(exitcode.Usage, "trust", "add", "bob@example.org", "--key-file", filepath.Join(t.TempDir(), "missing.asc"))
	r.want(exitcode.Usage, "trust", "add", "not-an-email", "--key-file", keyFile(t, "bob@example.org", false))
	r.want(exitcode.Usage, "trust", "add", "bob@example.org")
	r.want(exitcode.Usage, "trust", "add")
	r.want(exitcode.Usage, "trust", "remove")
	if list := trustList(t, r); len(list) != 0 {
		t.Errorf("refused adds wrote members: %+v", list)
	}
}

// writeTemp writes content to a temp file and returns its path.
func writeTemp(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTrustAddJSONEnvelope(t *testing.T) {
	t.Parallel()
	r := accountsRig(t)
	loginAs(t, r, userA, exitcode.OK)
	r.want(exitcode.OK, "trust", "add", "bob@example.org", "--key-file", keyFile(t, "bob@example.org", false), "--json")
	e := r.envelope()
	var view service.TrustedMemberView
	mustUnmarshal(t, e.Data, &view)
	if !e.OK || e.Command != "trust add" || view.Email != "bob@example.org" || view.Fingerprint == "" {
		t.Fatalf("envelope = %+v, data = %+v", e, view)
	}
	if r.errb.Len() != 0 {
		t.Errorf("stderr = %q, want empty in JSON mode", r.errb.String())
	}
}

// The same commands through the daemon answer the same, and the hub sees the
// calls (noInProcess proves the daemon path was used).
func TestTrustThroughTheDaemon(t *testing.T) {
	t.Parallel()
	served := newRig(t, nil)
	hub := newStubHub(&stubAPI{statusPhase: "ready"})
	hub.accounts[0].address = userA
	startDaemon(t, served, hub, nil)
	noInProcess(t, served)

	pub := keyFile(t, "bob@example.org", false)
	served.want(exitcode.OK, "trust", "add", "bob@example.org", "--key-file", pub, "--json")
	var view service.TrustedMemberView
	mustUnmarshal(t, served.envelope().Data, &view)
	if view.Email != "bob@example.org" || view.Fingerprint == "" {
		t.Fatalf("daemon add = %+v", view)
	}
	if list := trustList(t, served); len(list) != 1 || list[0].Email != "bob@example.org" {
		t.Fatalf("daemon list = %+v", list)
	}
	served.want(exitcode.OK, "trust", "remove", "bob@example.org", "--json")
	var left struct {
		Members []service.TrustedMemberView `json:"members"`
	}
	mustUnmarshal(t, served.envelope().Data, &left)
	if len(left.Members) != 0 {
		t.Errorf("daemon remove left %+v", left.Members)
	}
	want := []string{"trust-add 00000000 bob@example.org", "trust-list 00000000", "trust-remove 00000000 bob@example.org"}
	if calls := hub.calls(); !slices.Equal(calls, want) {
		t.Errorf("Hub calls = %v, want %v", calls, want)
	}
}

// armoredKey returns the armored public key and the fingerprint of a fresh key.
func armoredKey(t *testing.T, email string) (armored, fingerprint string) {
	t.Helper()
	k, err := crypto.GenerateKey("Member", email, "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	armored, err = k.GetArmoredPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	return armored, k.GetFingerprint()
}

func TestTrustLookupShowsTheFingerprintAndPinsNothing(t *testing.T) {
	t.Parallel()
	r := accountsRig(t)
	loginAs(t, r, userA, exitcode.OK)
	armored, fp := armoredKey(t, "bob@example.org")
	r.f.SetPKSKey("bob@example.org", armored)

	// The text names the member, the fingerprint to check and the command
	// that pins the key; the email is canonicalized lower case.
	r.want(exitcode.OK, "trust", "lookup", "Bob@Example.ORG")
	for _, want := range []string{"bob@example.org", fp, "trust add"} {
		if !strings.Contains(r.out.String(), want) {
			t.Errorf("trust lookup text misses %q:\n%s", want, r.out.String())
		}
	}
	if list := trustList(t, r); len(list) != 0 {
		t.Errorf("lookup pinned %+v, want nothing", list)
	}

	// The JSON envelope carries the fingerprint as data, not as text.
	r.want(exitcode.OK, "trust", "lookup", "bob@example.org", "--json")
	var view service.TrustedKeyView
	mustUnmarshal(t, r.envelope().Data, &view)
	if view.Email != "bob@example.org" || view.Fingerprint != fp {
		t.Errorf("lookup envelope data = %+v, want bob / %q", view, fp)
	}

	// The lookup needs no sign-in: it works signed out, as the list does.
	r.want(exitcode.OK, "logout")
	r.want(exitcode.OK, "trust", "lookup", "bob@example.org")

	// No key held for the address (the fake answers 404) and a bad email
	// are usage refusals.
	r.want(exitcode.Usage, "trust", "lookup", "nobody@example.org")
	r.want(exitcode.Usage, "trust", "lookup", "not-an-email")
	r.want(exitcode.Usage, "trust", "lookup")
	if list := trustList(t, r); len(list) != 0 {
		t.Errorf("refused lookups pinned %+v, want nothing", list)
	}
}

func TestTrustAddConfirmPinsOnlyOnMatch(t *testing.T) {
	t.Parallel()
	r := accountsRig(t)
	loginAs(t, r, userA, exitcode.OK)
	armored, fp := armoredKey(t, "bob@example.org")
	r.f.SetPKSKey("bob@example.org", armored)

	// A wrong fingerprint pins nothing; a grouped, upper-case reading of
	// the right one pins (the comparison ignores case and whitespace).
	r.want(exitcode.Usage, "trust", "add", "bob@example.org", "--confirm", "wrong-fp")
	if list := trustList(t, r); len(list) != 0 {
		t.Fatalf("a mismatch pinned %+v, want nothing", list)
	}
	grouped := strings.ToUpper(fp[:8] + " " + fp[8:])
	r.want(exitcode.OK, "trust", "add", "bob@example.org", "--confirm", grouped)
	if list := trustList(t, r); len(list) != 1 || list[0].Email != "bob@example.org" || list[0].Fingerprint != fp {
		t.Fatalf("trust list after confirm = %+v, want bob with %q", list, fp)
	}

	// A key rotated since the lookup pins nothing: the confirm no longer
	// matches what the server returns.
	armored2, fp2 := armoredKey(t, "bob@example.org")
	r.f.SetPKSKey("bob@example.org", armored2)
	r.want(exitcode.Usage, "trust", "add", "bob@example.org", "--confirm", fp)
	if list := trustList(t, r); len(list) != 1 || list[0].Fingerprint != fp {
		t.Errorf("a rotated key changed the list: %+v", list)
	}
	r.want(exitcode.OK, "trust", "add", "bob@example.org", "--confirm", fp2)
	if list := trustList(t, r); len(list) != 1 || list[0].Fingerprint != fp2 {
		t.Errorf("re-confirm with the new fingerprint = %+v, want one member with %q", list, fp2)
	}

	// Flag misuse: both ways at once, or neither.
	r.want(exitcode.Usage, "trust", "add", "bob@example.org", "--key-file", keyFile(t, "bob@example.org", false), "--confirm", fp2)
	r.want(exitcode.Usage, "trust", "add", "bob@example.org")
	if list := trustList(t, r); len(list) != 1 {
		t.Errorf("flag misuse changed the list: %+v", list)
	}
}

// The lookup and the confirmed add through the daemon answer the same, and
// the hub sees the calls (noInProcess proves the daemon path was used).
func TestTrustLookupAndFetchThroughTheDaemon(t *testing.T) {
	t.Parallel()
	served := newRig(t, nil)
	hub := newStubHub(&stubAPI{statusPhase: "ready"})
	hub.accounts[0].address = userA
	startDaemon(t, served, hub, nil)
	noInProcess(t, served)

	served.want(exitcode.OK, "trust", "lookup", "bob@example.org", "--json")
	var kv service.TrustedKeyView
	mustUnmarshal(t, served.envelope().Data, &kv)
	if kv.Email != "bob@example.org" || kv.Fingerprint != "fp-of-bob@example.org" {
		t.Fatalf("daemon lookup = %+v", kv)
	}
	if list := trustList(t, served); len(list) != 0 {
		t.Fatalf("daemon lookup pinned %+v, want nothing", list)
	}
	served.want(exitcode.Usage, "trust", "add", "bob@example.org", "--confirm", "wrong-fp")
	served.want(exitcode.OK, "trust", "add", "bob@example.org", "--confirm", "fp-of-bob@example.org", "--json")
	var view service.TrustedMemberView
	mustUnmarshal(t, served.envelope().Data, &view)
	if view.Email != "bob@example.org" || view.Fingerprint != "fp-of-bob@example.org" {
		t.Fatalf("daemon fetch = %+v", view)
	}
	if list := trustList(t, served); len(list) != 1 || list[0].Email != "bob@example.org" {
		t.Fatalf("daemon list = %+v", list)
	}
	want := []string{
		"trust-lookup 00000000 bob@example.org",
		"trust-list 00000000",
		"trust-fetch 00000000 bob@example.org wrong-fp",
		"trust-fetch 00000000 bob@example.org fp-of-bob@example.org",
		"trust-list 00000000",
	}
	if calls := hub.calls(); !slices.Equal(calls, want) {
		t.Errorf("Hub calls = %v, want %v", calls, want)
	}
}

func TestTrustLookupQuotesTheAddressInTheSuggestedCommand(t *testing.T) {
	t.Parallel()
	r := accountsRig(t)
	loginAs(t, r, userA, exitcode.OK)
	armored, fp := armoredKey(t, "o'brien@example.org")
	r.f.SetPKSKey("o'brien@example.org", armored)
	r.want(exitcode.OK, "trust", "lookup", "o'brien@example.org")
	// The suggested command quotes the address for the OS shell
	// (internal/shellquote: POSIX single quotes, PowerShell on Windows), so
	// an address with metacharacters survives being pasted.
	want := "pcb trust add " + shellquote.Quote("o'brien@example.org") + " --confirm " + fp
	if !strings.Contains(r.out.String(), want) {
		t.Errorf("lookup text misses the shell-quoted command %q:\n%s", want, r.out.String())
	}
	// A plain address needs no quotes on POSIX (the package leaves safe
	// words be); PowerShell's safe set does not include '@', so on Windows
	// the form is the package's own quoting.
	armored2, fp2 := armoredKey(t, "bob@example.org")
	r.f.SetPKSKey("bob@example.org", armored2)
	r.want(exitcode.OK, "trust", "lookup", "bob@example.org")
	plain := "pcb trust add " + shellquote.Quote("bob@example.org") + " --confirm " + fp2
	if !strings.Contains(r.out.String(), plain) {
		t.Errorf("lookup text misses the command %q:\n%s", plain, r.out.String())
	}
	if runtime.GOOS != "windows" {
		if want := "pcb trust add bob@example.org --confirm " + fp2; !strings.Contains(r.out.String(), want) {
			t.Errorf("POSIX: a plain address should stay unquoted, misses %q:\n%s", want, r.out.String())
		}
	}
}

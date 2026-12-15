package seal

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// EnvKeychain names another keychain file than the login keychain; the tests
// use it to stay off the developer's.
const EnvKeychain = "PCB_KEYCHAIN"

// SystemKeyring is the desktop keyring of this system: the login keychain on
// macOS, elsewhere the Secret Service of the session bus.
func SystemKeyring() Keyring {
	if runtime.GOOS == "darwin" {
		return Keychain(os.Getenv(EnvKeychain))
	}
	return DBusKeyring("")
}

// Keychain returns the Keyring of the macOS keychain file at path; "" is the
// user's default one, the login keychain.
//
// It runs macOS's own security command rather than calling the Security
// framework: an item is open without a question only to the program that made
// it, known by its signature, and pcb's releases have no signing identity, so
// pcb, pcb-ui and every new version would each make macOS ask. The item is
// then readable by the user's other programs, as with the Secret Service.
//
// The key goes through security's standard input, never its arguments. A
// locked keychain is ErrLocked and never prompts: security would open a
// dialog, so its state is asked first. Delete works on a locked one.
func Keychain(path string) Keyring { return keychain{path: path, run: runTool} }

type keychain struct {
	path string
	// run runs a macOS tool with stdin and returns its output and exit code.
	run func(ctx context.Context, stdin, name string, args ...string) (stdout, stderr string, code int, err error)
}

const (
	securityBin  = "/usr/bin/security"
	osascriptBin = "/usr/bin/osascript"
	// keychainTimeout bounds one call of a tool.
	keychainTimeout = 10 * time.Second
	// security exits with the low byte of the OSStatus.
	codeNotFound = 44 // errSecItemNotFound, -25300
	codeNoPrompt = 36 // errSecInteractionNotAllowed, -25308: locked, and no session to ask in
	// keychainUnlocked is kSecUnlockStateStatus.
	keychainUnlocked = 1
)

// statusScript prints the OSStatus and the state bits of the keychain at
// argv[0] (none: the default one). SecKeychainGetStatus never prompts; the
// security command has nothing that does not.
const statusScript = `ObjC.import("Security");
function run(argv) {
  const ref = Ref(), bits = Ref();
  let err = argv.length ? $.SecKeychainOpen(argv[0], ref) : $.SecKeychainCopyDefault(ref);
  if (!err) err = $.SecKeychainGetStatus(ref[0], bits);
  return err + " " + (err ? 0 : bits[0]);
}`

// KeychainError is a keychain that cannot be used: errors.Is(err,
// ErrNoService) holds, whose own text names the Secret Service.
type KeychainError struct{ Cause string }

func (e *KeychainError) Error() string        { return "the macOS keychain cannot be used: " + e.Cause }
func (e *KeychainError) Is(target error) bool { return target == ErrNoService }

func runTool(ctx context.Context, stdin, name string, args ...string) (string, string, int, error) {
	ctx, cancel := context.WithTimeout(ctx, keychainTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // G204: one of the two constants above, never a shell
	cmd.WaitDelay = time.Second
	var out, errb bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(stdin), &out, &errb
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return "", "", 0, fmt.Errorf("%s did not answer: %w", name, ctx.Err())
	case errors.As(err, &ee) && ee.Exited():
		return out.String(), errb.String(), ee.ExitCode(), nil
	}
	return out.String(), errb.String(), 0, err
}

func (k keychain) Locked(ctx context.Context) (bool, error) {
	args := []string{"-l", "JavaScript", "-e", statusScript}
	if k.path != "" {
		args = append(args, k.path)
	}
	out, stderr, code, err := k.run(ctx, "", osascriptBin, args...)
	if err != nil {
		return false, &KeychainError{Cause: err.Error()}
	}
	status, bits, _ := strings.Cut(strings.TrimSpace(out), " ")
	n, err := strconv.Atoi(bits)
	switch {
	case code != 0 || err != nil:
		return false, &KeychainError{Cause: strings.TrimSpace(out + " " + stderr)}
	case status != "0":
		return false, &KeychainError{Cause: "OSStatus " + status}
	}
	return n&keychainUnlocked == 0, nil
}

// unlocked is nil when the keychain can be used without a dialog.
func (k keychain) unlocked(ctx context.Context) error {
	locked, err := k.Locked(ctx)
	if err == nil && locked {
		return ErrLocked
	}
	return err
}

// item is the arguments naming the item of attrs: its service is the label
// people see in Keychain Access, its account the state directory.
func (k keychain) item(attrs map[string]string) []string {
	args := []string{"-s", itemLabel, "-a", attrs["state"]}
	if k.path != "" {
		args = append(args, k.path)
	}
	return args
}

func (k keychain) Get(ctx context.Context, attrs map[string]string) ([]byte, error) {
	if err := k.unlocked(ctx); err != nil {
		return nil, err
	}
	out, stderr, code, err := k.run(ctx, "", securityBin, append([]string{"find-generic-password", "-w"}, k.item(attrs)...)...)
	if err := toolError(stderr, code, err); err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(strings.TrimSpace(out))
	if err != nil { // not a key pcb wrote; the text may be a secret
		return nil, fmt.Errorf("%w: the keychain item for %s is not a key of pcb", ErrCorrupt, attrs["state"])
	}
	return key, nil
}

func (k keychain) Set(ctx context.Context, label string, attrs map[string]string, secret []byte) error {
	if err := k.unlocked(ctx); err != nil {
		return err
	}
	args := append([]string{"add-generic-password", "-U", "-l", label, "-w", hex.EncodeToString(secret)}, k.item(attrs)...)
	var line strings.Builder
	for _, a := range args {
		if strings.ContainsAny(a, "\n\r\x00") { // it would end the command
			return errors.New("the keychain cannot name a state directory with a line break in its path")
		}
		line.WriteString(`"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(a) + `" `)
	}
	// security -i exits 0 even when its command failed: what it says on
	// stderr tells, and SecretService reads the item back.
	_, stderr, code, err := k.run(ctx, line.String()+"\n", securityBin, "-i")
	if err == nil && code == 0 && strings.TrimSpace(stderr) != "" {
		return &KeychainError{Cause: strings.TrimSpace(stderr)}
	}
	return toolError(stderr, code, err)
}

func (k keychain) Delete(ctx context.Context, attrs map[string]string) error {
	for {
		_, stderr, code, err := k.run(ctx, "", securityBin, append([]string{"delete-generic-password"}, k.item(attrs)...)...)
		err = toolError(stderr, code, err)
		if errors.Is(err, ErrNoKey) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// toolError is what security's outcome means.
func toolError(stderr string, code int, err error) error {
	switch {
	case err != nil:
		return &KeychainError{Cause: err.Error()}
	case code == 0:
		return nil
	case code == codeNotFound:
		return ErrNoKey
	case code == codeNoPrompt:
		return ErrLocked
	}
	return &KeychainError{Cause: strings.TrimSpace(fmt.Sprintf("%s (exit %d)", strings.TrimSpace(stderr), code))}
}

package service

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/access"
	"github.com/Barben360/proton-calendar-bridge/internal/acl"
	"github.com/Barben360/proton-calendar-bridge/internal/atomicfile"
	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/filelock"
	"github.com/Barben360/proton-calendar-bridge/internal/loginguard"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
	"github.com/Barben360/proton-calendar-bridge/internal/store/seal"
)

const (
	// pendingExpiry is how long a pending add (stopped by a CAPTCHA) is
	// kept: the first Hub open after it removes the account (design §4.3).
	pendingExpiry = 24 * time.Hour
	// abandonedAge is the age past which OpenHub removes an abandoned add's
	// directory (ruling R11): a younger one may be another process's add,
	// waiting for its 2FA code for up to pendingTTL.
	abandonedAge = pendingTTL + time.Minute
	// layoutLockName serialises the migrations of the state layout.
	layoutLockName = "layout.lock"
)

// HubOptions build a Hub: the Options every account's Local shares, with
// Dirs.State the state root. GuardDir is the root and the Limiter and the
// Sealer are one for every account.
type HubOptions struct {
	Options
	// Keyring is the desktop keyring a new state may seal with and an
	// existing secret-service state does; nil means seal.SystemKeyring().
	Keyring Keyring
}

// Keyring is the desktop keyring (the freedesktop Secret Service, or the
// macOS keychain) the Hub
// seals with when the state's layout says secret-service: the same method
// set as seal.Keyring, so a seal.Keyring value is one, and callers that
// may not import the store (internal/ui) can pass one.
type Keyring interface {
	Get(ctx context.Context, attrs map[string]string) ([]byte, error)
	Set(ctx context.Context, label string, attrs map[string]string, secret []byte) error
	Locked(ctx context.Context) (bool, error)
	Delete(ctx context.Context, attrs map[string]string) error
}

// Hub holds every account of a state directory, one Local per account
// directory (accounts/<local-id>/). It adds an account by login, signs one
// out, removes it and switches its CalDAV adapter.
//
// An account is pending while its add has not completed a first login:
// stopped by a CAPTCHA (it expires pendingExpiry after its creation), or
// waiting for its 2FA code in this Hub. An abandoned add (no Proton user,
// never logged in, no data, no CAPTCHA and no 2FA code awaited here) is
// removed lazily (ruling R11).
type Hub struct {
	o    Options // shared by every Local; Dirs.State is the root
	root string

	logins atomic.Bool // a Login or SubmitTOTP runs: another is refused
	ops    sync.Mutex  // serialises what changes the accounts: logins, sign-outs, removals, switches, sweeps

	mu       sync.Mutex // guards accounts, closed, changes, onOpen, stops and onPark; never held across a Local call
	accounts map[string]*hubAccount
	closed   bool
	changes  []func()
	onOpen   func(*Local)    // tests only: runs on every Local the Hub opens
	stops    uint64          // the parks and waits of the serve loops so far, in order
	onPark   func(id string) // tests only: runs once a loop parked its account and cleared its loop

	// srv serialises the start and the stop of the serve loops (loops,
	// Serve's start and end). Taken after ops, before mu; never held by a
	// loop.
	srv     sync.Mutex
	serving *hubServe // Serve's run, nil outside Serve; guarded by srv
}

// hubAccount is one account of the Hub.
type hubAccount struct {
	id, dir string
	local   *Local

	// Guarded by Hub.mu: stopped and stopErr are set when the account's
	// serve loop ended on an error not caused by its context (parked);
	// state is the loop's last state ("" while it starts), waitErr why it
	// waits for a login; stopSeq orders its last park or wait among the
	// accounts' (Hub.stops).
	stopped *StopInfo
	stopErr error
	state   ServeState
	waitErr error
	stopSeq uint64

	// gate is held for reading by every call through the API Account
	// hands out, and for writing while the account is deleted (retire),
	// so no call in flight writes into a directory being removed.
	gate    sync.RWMutex
	removed bool // the account is gone: calls through its API fail; written under gate

	lmu      sync.Mutex                  // guards removing, long, loop and ended; taken before Hub.mu when both are held
	removing bool                        // retire has begun: a long call starts already ended, no loop starts
	long     map[*int]context.CancelFunc // the long calls in flight (Serve, WatchSync), ended by retire
	loop     *accountLoop                // the Hub's serve loop of the account, nil when none runs
	ended    <-chan struct{}             // the end (done) of the account's last loop started, nil before the first
}

// enter admits a call through a's API, or refuses it once a is removed.
func (a *hubAccount) enter() (func(), error) {
	a.gate.RLock()
	if a.removed {
		a.gate.RUnlock()
		return nil, noAccount(a.id, "see pcb account list")
	}
	return a.gate.RUnlock, nil
}

// enterLong admits a long call (Serve, WatchSync) on a context retire
// cancels.
func (a *hubAccount) enterLong(ctx context.Context) (context.Context, func(), error) {
	ctx, cancel := context.WithCancel(ctx)
	key := new(int)
	a.lmu.Lock()
	if a.removing {
		cancel()
	}
	if a.long == nil {
		a.long = map[*int]context.CancelFunc{}
	}
	a.long[key] = cancel
	a.lmu.Unlock()
	leave, err := a.enter()
	end := func() {
		a.lmu.Lock()
		delete(a.long, key)
		a.lmu.Unlock()
		cancel()
	}
	if err != nil {
		end()
		return nil, nil, err
	}
	return ctx, func() { leave(); end() }, nil
}

// retire deletes a: it ends the long calls through its API and its serve
// loop, waiting for the loop to end (ruling R18), waits for the other
// calls, runs before (whose error leaves a as it was: gone false; the
// caller starts its loop again), then closes a's Local and removes its
// directory with no call in flight (gone true, err the removal's). Calls
// through its API then fail.
func (a *hubAccount) retire(before func() error) (gone bool, err error) {
	a.lmu.Lock()
	a.removing = true
	for _, cancel := range a.long {
		cancel()
	}
	run := a.loop
	a.lmu.Unlock()
	run.stop()
	a.gate.Lock()
	defer a.gate.Unlock()
	if before != nil {
		if err := before(); err != nil {
			a.lmu.Lock()
			a.removing = false
			a.lmu.Unlock()
			return false, err
		}
	}
	a.removed = true
	_ = a.local.Close()
	return true, os.RemoveAll(a.dir)
}

// OpenHub opens the accounts of o.Dirs.State. A state without layout.json
// (M5's, or a new one) is first moved to the per-account layout, under the
// root's layout.lock and sync.lock, both taken without waiting: an M5 pcb
// holding sync.lock is Blocked (ruling R2: with the layout in place neither
// is touched). A new state (no layout.json, no account, no legacy file, no
// interrupted migration) instead gets its sealer chosen (chooseSealerOn)
// and recorded in layout.json under the same locks; an existing layout is
// never probed, and o.Sealer, when set, wins. It removes the pending adds
// older than pendingExpiry and the abandoned adds older than abandonedAge,
// and opens a Local per other account directory.
func OpenHub(o HubOptions) (*Hub, error) {
	base := o.Options
	if base.Dirs.State == "" || base.Config.Proton.BaseURL == "" || base.Config.Secrets.KeyFile == "" {
		return nil, usage("the service needs the state directory, the Proton base URL and the key file", "load the configuration with config.Load")
	}
	if base.Now == nil {
		base.Now = time.Now
	}
	if base.Limiter == nil {
		base.Limiter = access.NewLimiter(base.Now)
	}
	root := base.Dirs.State
	base.GuardDir = root
	if err := acl.MkdirAll(root); err != nil {
		if cerr := checkStateRoot(root); cerr != nil { // made meanwhile, not as pcb makes it
			return nil, cerr
		}
		return nil, blocked("cannot create the state directory "+root, "make sure its parent directory is writable by this user")
	}
	// Windows: the files written here take its access list.
	if err := checkStateRoot(root); err != nil {
		return nil, err
	}
	// A crash while a DPAPI key was being created left its temporary file
	// (a protected key) here; the accounts' own are their Local's.
	atomicfile.RemoveStale(root, base.Now(), atomicfile.KeyPrefix)
	kr := o.Keyring
	if kr == nil {
		kr = seal.SystemKeyring()
	}
	var choose func() (string, string, error)
	if base.Sealer == nil {
		choose = func() (string, string, error) { return chooseSealerOn(runtime.GOOS, base.Config.Secrets.Backend, kr) }
	}
	chosen := func(name, reason string) {
		log := base.Logger
		if log == nil {
			log = slog.New(slog.DiscardHandler)
		}
		logSealerChoice(log, root, base.Config.Secrets.Backend, name, reason, base.Now())
	}
	info, err := store.ReadLayout(root)
	if err == nil && info.Version != store.LayoutVersion {
		if err = migrateLayout(root, choose, chosen); err == nil {
			info, err = store.ReadLayout(root)
		}
	}
	if err != nil {
		return nil, layoutError(err, root, info.Legacy)
	}
	if base.Sealer == nil {
		if base.Sealer, err = NewSealer(root, info.Sealer, base.Config.Secrets.KeyFile, kr); err != nil {
			return nil, err
		}
	}
	h := &Hub{o: base, root: root, accounts: map[string]*hubAccount{}}
	now := base.Now()
	for _, id := range info.Accounts {
		dir := store.AccountDir(root, id)
		switch classify(dir, now) {
		case dirRemove:
			_ = os.RemoveAll(dir)
			h.log().Info("removed an add that never logged in", "account", id, "by", "OpenHub")
			continue
		case dirSkip:
			continue
		case dirOpen: // opened below
		}
		l, err := h.newLocal(dir)
		if err != nil {
			_ = h.Close()
			return nil, err
		}
		backfillAddress(l)
		h.accounts[id] = &hubAccount{id: id, dir: dir, local: l}
	}
	return h, nil
}

// backfillAddress writes into l's state.json the address an M5 state
// lacks (only an M6 login writes it): the username of its sealed account
// (ruling R16). Best effort: without a readable session it stays empty.
func backfillAddress(l *Local) {
	dir := l.o.Dirs.State
	st, err := store.LoadState(dir)
	if err != nil || st.Address != "" || !exists(l.secrets.Path) {
		return
	}
	accounts, err := l.secrets.Load()
	if err != nil {
		return
	}
	acc, ok := accounts[st.AccountID]
	if !ok || acc.Username == "" {
		return
	}
	_ = store.UpdateState(dir, func(s *store.State) error {
		if s.Address != "" || s.AccountID != st.AccountID {
			return store.ErrStateUnchanged
		}
		s.Address = acc.Username
		return nil
	})
}

// migrateLayout moves root to the per-account layout under its layout.lock
// and its sync.lock, neither waited for. A new state (see OpenHub) is
// instead created with the sealer choose names, when choose is not nil
// (ruling P2); Migrate then finds version 2 and does nothing. The choice is
// passed to chosen once layout.json records it.
func migrateLayout(root string, choose func() (string, string, error), chosen func(name, reason string)) error {
	unlockLayout, err := tryLock(root, layoutLockName, "another pcb is moving the state to the per-account layout", "run the command again in a moment")
	if err != nil {
		return err
	}
	defer unlockLayout()
	unlockSync, err := tryLock(root, syncLockName, "another pcb holds the state", "stop the running pcb first")
	if err != nil {
		return err
	}
	defer unlockSync()
	if choose != nil {
		// Read again under the lock: another pcb may have created it.
		if info, err := store.ReadLayout(root); err == nil && newState(info) {
			name, reason, err := choose()
			if err != nil {
				return err
			}
			if err := store.CreateLayout(root, name); err != nil {
				return blocked("cannot create the state layout in "+root, "make sure "+root+" is writable by this user")
			}
			chosen(name, reason)
		}
	}
	_, _, err = store.Migrate(root, func() (string, error) {
		return store.NewLocalID(func(id string) bool { return exists(store.AccountDir(root, id)) })
	})
	return err
}

// newState reports whether info is a state nothing was ever written to.
func newState(info store.LayoutInfo) bool {
	return info.Version == 0 && len(info.Accounts) == 0 && len(info.Legacy) == 0 && info.Migrating == ""
}

// ProbeTimeout is how long a new state waits for the desktop keyring to
// answer before it counts as absent.
var ProbeTimeout = probeTimeoutOn(runtime.GOOS)

// probeTimeoutOn is 2 s, and 10 s on macOS: there each question starts
// osascript, slow the first time, and a timeout would fix a new state to the
// key file for good.
func probeTimeoutOn(goos string) time.Duration {
	if goos == "darwin" {
		return 10 * time.Second
	}
	return 2 * time.Second
}

// chooseSealerOn is the sealer a new state records on goos (a
// runtime.GOOS), by [secrets] backend. On Windows: keyfile, else dpapi (the
// config refuses secret-service there), the keyring never probed.
// Elsewhere: keyfile, secret-service (refused, exit 10, when the keyring
// cannot be used) or auto (secret-service when the keyring answers within
// ProbeTimeout and is unlocked, else keyfile). reason is why auto fell back
// to the key file ("" otherwise).
func chooseSealerOn(goos, backend string, kr Keyring) (name, reason string, err error) {
	if backend == "keyfile" {
		return SealerKeyFile, "", nil
	}
	if goos == "windows" {
		return SealerDPAPI, "", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), ProbeTimeout)
	defer cancel()
	err = seal.Probe(ctx, kr)
	switch {
	case err == nil:
		return SealerSecretService, "", nil
	case backend == "secret-service" && errors.As(err, new(*seal.KeychainError)):
		return "", "", mustAct("[secrets] backend is secret-service but the desktop keyring cannot be used: "+err.Error(),
			"check the login keychain in Keychain Access, or set [secrets] backend to keyfile")
	case backend == "secret-service":
		return "", "", mustAct("[secrets] backend is secret-service but the desktop keyring cannot be used: "+err.Error(),
			"unlock the keyring and start a Secret Service (GNOME Keyring, KWallet), or set [secrets] backend to keyfile")
	}
	return SealerKeyFile, probeReason(err), nil
}

// probeReason is why the keyring probe failed, for the log and pcb doctor.
func probeReason(err error) string {
	switch {
	case errors.As(err, new(*seal.KeychainError)):
		return err.Error()
	case errors.Is(err, seal.ErrLocked):
		return "the desktop keyring was locked"
	case errors.Is(err, seal.ErrNoService):
		return "no Secret Service answered on the session bus"
	case errors.Is(err, context.DeadlineExceeded):
		return "the desktop keyring did not answer within " + ProbeTimeout.String()
	}
	return "the desktop keyring could not be used: " + err.Error()
}

// logSealerChoice logs the sealer a new state got: Info for the keyring
// or an explicit key file, Warn with the reason when auto fell back to the
// key file, whose reason is then recorded beside layout.json (best effort:
// it only explains).
func logSealerChoice(log *slog.Logger, root, backend, name, reason string, at time.Time) {
	if reason == "" {
		log.Info("sealer chosen", "sealer", name, "backend", backend)
		return
	}
	log.Warn("sealer chosen", "sealer", name, "backend", backend, "reason", reason,
		"hint", "the state keeps the key file: [secrets] backend only chooses for a new state")
	_ = store.WriteSealerChoice(root, store.SealerChoice{Sealer: name, Reason: reason, At: at.UTC()})
}

// NewSealer is the sealer layout.json names for the state root: the key
// file's, DPAPI's with its one key in the root (seal.DPAPIKeyName), or the
// desktop keyring's with its one key for the whole root (its absolute path
// names the keyring item). pcb doctor builds the sealer through it too.
func NewSealer(root, name, keyFile string, kr Keyring) (seal.Sealer, error) {
	switch name {
	case SealerDPAPI:
		return &seal.DPAPI{Path: filepath.Join(root, seal.DPAPIKeyName)}, nil
	case SealerSecretService:
		abs, err := filepath.Abs(root)
		if err != nil {
			return nil, blocked("cannot resolve the state directory "+root, "give an absolute state directory")
		}
		return &seal.SecretService{Keyring: kr, StateDir: abs}, nil
	}
	return &seal.KeyFile{Path: keyFile}, nil
}

// DeleteSealingKey deletes the desktop keyring item ("pcb sealing key") of
// the state root, for pcb uninstall --delete-data (ruling R13): nothing to
// delete is no error. A locked keyring or none answering is the error the
// commands give for it ("the desktop keyring is locked", "... is not
// available"). pcb account remove never calls it: the key is the state's.
func DeleteSealingKey(ctx context.Context, root string, kr Keyring) error {
	s, err := NewSealer(root, SealerSecretService, "", kr)
	if err != nil {
		return err
	}
	ss, ok := s.(*seal.SecretService)
	if !ok {
		return errors.New("the sealer is not the Secret Service one")
	}
	if err := ss.DeleteKey(ctx); err != nil {
		return mapError(err, keyringRef)
	}
	return nil
}

// tryLock takes dir/name without waiting; held, it is Blocked with msg and
// hint. Where file locks are unsupported (neither Unix nor Windows) there is
// no lock to take.
func tryLock(dir, name, msg, hint string) (func(), error) {
	unlock, ok, err := filelock.TryLock(filepath.Join(dir, name))
	switch {
	case errors.Is(err, filelock.ErrUnsupported):
		return func() {}, nil
	case err != nil:
		return nil, blocked("cannot take "+name+" in "+dir, "make sure "+dir+" is writable by this user")
	case !ok:
		return nil, blocked(msg, hint)
	}
	return unlock, nil
}

// exists reports whether path exists; a doubt counts as existing.
func exists(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// What OpenHub does with an account directory.
type dirAction int

const (
	dirOpen   dirAction = iota // an account
	dirRemove                  // an expired pending add, or an old abandoned one
	dirSkip                    // a young abandoned add: maybe another process's in flight
)

func classify(dir string, now time.Time) dirAction {
	st, err := store.LoadState(dir)
	switch {
	case err != nil:
		return dirOpen
	case neverLoggedIn(st) && st.Phase == store.PhaseNeedsCaptcha:
		if !st.Created.IsZero() && now.Sub(st.Created) > pendingExpiry {
			return dirRemove
		}
		return dirOpen
	case abandonedState(dir, st):
		fi, err := os.Stat(dir)
		if err != nil {
			return dirOpen
		}
		if now.Sub(fi.ModTime()) > abandonedAge {
			return dirRemove
		}
		return dirSkip
	}
	return dirOpen
}

// neverLoggedIn reports whether st is an account's that never completed a
// login: no Proton user and no secrets ever sealed (a sign-out keeps the
// sealed generation, so a signed-out account is not one).
func neverLoggedIn(st store.State) bool { return st.AccountID == "" && st.SecretsGeneration == 0 }

// abandonedState reports whether the account directory dir, whose
// state.json is st, is an abandoned add (ruling R11): never logged in, not
// stopped by a CAPTCHA, and holding no data (sealed secrets, CalDAV
// clients, trusted members, event cache). Whether a 2FA code is awaited is
// the caller's.
func abandonedState(dir string, st store.State) bool {
	if !neverLoggedIn(st) || st.Phase == store.PhaseNeedsCaptcha {
		return false
	}
	db := cache.Path(dir)
	for _, p := range []string{filepath.Join(dir, "secrets.sealed"), filepath.Join(dir, "answers.sealed"), filepath.Join(dir, "aliases.sealed"), filepath.Join(dir, "invites.sealed"), filepath.Join(dir, "trusted.sealed"), filepath.Join(dir, "trusted.lock"), filepath.Join(dir, "clients.json"), db, db + "-wal", db + "-shm"} {
		if exists(p) {
			return false
		}
	}
	return true
}

// newLocal opens the Local of the account directory dir.
func (h *Hub) newLocal(dir string) (*Local, error) {
	o := h.o
	o.Dirs.State = dir
	l, err := NewLocal(o)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	hook := h.onOpen
	h.mu.Unlock()
	if hook != nil {
		hook(l)
	}
	return l, nil
}

// list is the Hub's accounts, none once closed.
func (h *Hub) list() []*hubAccount {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*hubAccount, 0, len(h.accounts))
	for _, a := range h.accounts {
		out = append(out, a)
	}
	return out
}

func (h *Hub) isClosed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

// described is what an account's files and its Local say of it, with no
// network call and no secret opened.
type described struct {
	st       store.State
	readable bool      // state.json could be read
	held     *loginWho // the login waiting for its 2FA code, nil if none
	address  string
	pending  bool
}

func inspect(a *hubAccount) described {
	d := described{held: a.local.waitingLogin()}
	st, err := store.LoadState(a.dir)
	d.st, d.readable = st, err == nil
	d.address = st.Address
	if d.address == "" && d.held != nil {
		d.address = d.held.username
	}
	d.pending = d.readable && neverLoggedIn(st) && (st.Phase == store.PhaseNeedsCaptcha || d.held != nil)
	return d
}

// info is a's AccountInfo. Its phase is Status's; a state.json that
// cannot be read is needs-login, as Status says of unreadable secrets.
func (h *Hub) info(a *hubAccount) AccountInfo {
	d := inspect(a)
	info := AccountInfo{ID: a.id, Address: d.address, Pending: d.pending, CalDAV: switchOn(d.st.CalDAV)}
	info.MCPMode = mcpMode(d.st)
	info.MCP = info.MCPMode != MCPOff
	info.Answers, info.Aliases, info.Invites = d.st.Answers, d.st.Aliases, d.st.InvitesOn()
	h.mu.Lock()
	if a.stopped != nil {
		s := *a.stopped
		info.Stopped = &s
	}
	h.mu.Unlock()
	if s, err := a.local.Status(context.Background()); err == nil {
		info.Phase = s.Phase
	} else {
		info.Phase = string(store.PhaseNeedsLogin)
	}
	return info
}

func (h *Hub) infos(list []*hubAccount) []AccountInfo {
	out := make([]AccountInfo, 0, len(list))
	for _, a := range list {
		out = append(out, h.info(a))
	}
	slices.SortFunc(out, func(x, y AccountInfo) int {
		if c := strings.Compare(strings.ToLower(x.Address), strings.ToLower(y.Address)); c != 0 {
			return c
		}
		return strings.Compare(x.ID, y.ID)
	})
	return out
}

// Accounts lists the accounts, pending ones included, sorted by address.
func (h *Hub) Accounts() []AccountInfo {
	h.sweep()
	return h.infos(h.list())
}

// Account chooses an account: selector is its local ID or its address
// (case-insensitive), a pending account included; empty, it is the only
// account that is not pending. Unknown or several are Usage errors, none
// ready MustAct (SelectAccount); several carry a *SeveralAccountsError
// listing them.
func (h *Hub) Account(selector string) (API, AccountInfo, error) {
	h.sweep()
	a, err := h.pick(selector)
	if err != nil {
		return nil, AccountInfo{}, err
	}
	return accountAPI{a}, h.info(a), nil
}

// Agenda is the Agenda of the account selector names, chosen as Account
// chooses; it answers like Account's API once the account is removed.
func (h *Hub) Agenda(selector string) (Agenda, AccountInfo, error) {
	h.sweep()
	a, err := h.pick(selector)
	if err != nil {
		return nil, AccountInfo{}, err
	}
	return accountAPI{a}, h.info(a), nil
}

func (h *Hub) pick(selector string) (*hubAccount, error) {
	if h.isClosed() {
		return nil, errClosed()
	}
	list := h.list()
	info, err := SelectAccount(lightInfos(list), selector)
	var several *SeveralAccountsError
	if errors.As(err, &several) {
		return nil, severalAccounts(h.infos(byIDs(list, several.Accounts)))
	}
	if err != nil {
		return nil, err
	}
	return byIDs(list, []AccountInfo{info})[0], nil
}

// SelectAccount is the account of list that selector names: its local ID,
// else its address (case-insensitively), a pending account included.
// Empty, it is the only account of list that is not pending. It refuses
// a selector that names none (Usage) and an empty one with no account
// ready (MustAct, ruling R38), both with ErrNoAccount as cause, and an
// empty one with several ready (Usage), with a *SeveralAccountsError
// listing them in list's order.
// Hub.Account chooses with it; so does the CLI, over a daemon's list.
func SelectAccount(list []AccountInfo, selector string) (AccountInfo, error) {
	if selector != "" {
		for _, info := range list {
			if info.ID == selector {
				return info, nil
			}
		}
		for _, info := range list {
			if strings.EqualFold(info.Address, selector) {
				return info, nil
			}
		}
		return AccountInfo{}, noAccount(selector, "see pcb account list")
	}
	var ready []AccountInfo
	pending := 0
	for _, info := range list {
		if info.Pending {
			pending++
		} else {
			ready = append(ready, info)
		}
	}
	switch len(ready) {
	case 1:
		return ready[0], nil
	case 0:
		if pending > 0 {
			return AccountInfo{}, noReadyAccount("finish the pending login (pcb login resume), or add an account with pcb login")
		}
		return AccountInfo{}, noReadyAccount("add one with pcb login")
	}
	return AccountInfo{}, severalAccounts(ready)
}

// lightInfos is what SelectAccount needs of each account of list (its
// local ID, address and pending flag), read without asking its Local.
func lightInfos(list []*hubAccount) []AccountInfo {
	out := make([]AccountInfo, 0, len(list))
	for _, a := range list {
		d := inspect(a)
		out = append(out, AccountInfo{ID: a.id, Address: d.address, Pending: d.pending})
	}
	return out
}

// byIDs is the accounts of list that infos name, in infos' order.
func byIDs(list []*hubAccount, infos []AccountInfo) []*hubAccount {
	out := make([]*hubAccount, 0, len(infos))
	for _, info := range infos {
		for _, a := range list {
			if a.id == info.ID {
				out = append(out, a)
			}
		}
	}
	return out
}

// sweep removes the abandoned adds, unless an operation that changes the
// accounts runs (a login sweeps itself).
func (h *Hub) sweep() {
	if !h.ops.TryLock() {
		return
	}
	changed := h.sweepLocked()
	h.ops.Unlock()
	h.notify(changed)
}

// sweepLocked removes the abandoned adds. It holds ops.
func (h *Hub) sweepLocked() bool {
	changed := false
	for _, a := range h.list() {
		if abandoned(a) {
			h.drop(a)
			h.log().Info("removed an add that never logged in", "account", a.id, "by", "sweep")
			changed = true
		}
	}
	return changed
}

// abandoned reports whether a is an abandoned add (ruling R11).
func abandoned(a *hubAccount) bool {
	if a.local.waitingLogin() != nil {
		return false
	}
	st, err := store.LoadState(a.dir)
	return err == nil && abandonedState(a.dir, st)
}

// drop takes a out of the Hub and deletes its directory.
func (h *Hub) drop(a *hubAccount) {
	h.mu.Lock()
	delete(h.accounts, a.id)
	h.mu.Unlock()
	discard(a)
}

// discard closes a's Local and deletes its directory (retire), best
// effort: what is left is removed by a later OpenHub.
func discard(a *hubAccount) {
	_, _ = a.retire(nil)
}

// insert adds a to the Hub; closed meanwhile, it closes a's Local instead
// and reports false.
func (h *Hub) insert(a *hubAccount) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		_ = a.local.Close()
		return false
	}
	h.accounts[a.id] = a
	return true
}

// OnChange makes f run after an account is added (pending included),
// completes its first login, is signed out, is removed, has its CalDAV
// switched, its trusted members changed (issue #188), or is parked (from
// Serve's goroutine) or restarted. f runs on the goroutine of the change,
// outside the Hub's locks: it may call the Hub.
func (h *Hub) OnChange(f func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.changes = append(h.changes, f)
}

func (h *Hub) notify(changed bool) {
	if !changed {
		return
	}
	h.mu.Lock()
	callbacks := slices.Clone(h.changes)
	h.mu.Unlock()
	for _, f := range callbacks {
		f()
	}
}

// LoginInProgress reports whether a login call runs (Login, SubmitTOTP):
// pcb-ui refuses an agent's login meanwhile, since raising the wizard would
// cancel the person's (review M5).
func (h *Hub) LoginInProgress() bool { return h.logins.Load() }

// begin takes the login slot and ops: a second login is refused at once,
// as ctl's oneLogin does.
func (h *Hub) begin() (func(), error) {
	if !h.logins.CompareAndSwap(false, true) {
		return nil, mustAct("a login is already in progress", "wait for it to end, then see pcb status")
	}
	h.ops.Lock()
	return func() {
		h.ops.Unlock()
		h.logins.Store(false)
	}, nil
}

// Login logs in to the account whose address is req.Username
// (case-insensitive), pending or not; with none it adds an account: a new
// directory, removed again if the login fails, kept as a pending account
// when Proton asks for a CAPTCHA or a 2FA code. A Proton user that is
// already another account's is refused (MustAct naming it): the session
// the login opened is revoked and an add's directory removed. One login
// runs at a time. The result's Account is the local ID.
func (h *Hub) Login(ctx context.Context, req LoginRequest) (LoginResult, error) {
	res, changed, err := h.login(ctx, req)
	h.loops()
	h.notify(changed)
	return res, err
}

// LoginWait is how long the login guard still refuses any login, a recorded
// Proton Retry-After (0 when none): no Proton call, for a caller that would
// otherwise start a login it must refuse.
func (h *Hub) LoginWait() (time.Duration, error) {
	wait, err := loginguard.Remaining(h.o.GuardDir, h.o.Now(), h.log())
	if err != nil {
		return 0, mapError(err, "")
	}
	return wait, nil
}

// Sealer is the name of what seals the state's secrets: SealerKeyFile,
// SealerSecretService or SealerDPAPI.
func (h *Hub) Sealer() string { return h.o.Sealer.Name() }

// log is the Hub's logger (Options.Logger), or one that drops everything.
func (h *Hub) log() *slog.Logger {
	if h.o.Logger != nil {
		return h.o.Logger
	}
	return slog.New(slog.DiscardHandler)
}

// loginEntry is req's Entry, EntryCLI when empty.
func loginEntry(req LoginRequest) string {
	if req.Entry == "" {
		return EntryCLI
	}
	return req.Entry
}

// logOutcome logs at Info how a login (msg) of the account id (when one
// was chosen) ended. It
// holds no credential, no CAPTCHA URL or token and no address: the reason of
// a refusal goes through redact.
func (h *Hub) logOutcome(msg string, args []any, id string, res LoginResult, err error) {
	if id != "" {
		args = append(args, "account", id)
	}
	if err == nil {
		outcome := string(res.State)
		switch res.State {
		case StateNeedsTOTP:
			outcome = "needs-2fa"
		case StateNeedsMailboxPassword:
			outcome = "needs-mailbox-password"
		case StateReady, StateNeedsCaptcha: // the state's own name
		}
		args = append(args, "outcome", outcome)
	} else if d, ok := loginWait(err); ok {
		args = append(args, "outcome", "too-soon", "wait", d.Round(time.Second).String())
	} else {
		args = append(args, "outcome", "refused", "exit", int(exitcode.From(err)), "reason", redact(err.Error()))
	}
	h.log().Info(msg, args...)
}

var (
	urlPattern     = regexp.MustCompile(`https?://\S+`)
	addressPattern = regexp.MustCompile(`\S+@\S+`)
)

// redact takes the URLs and the addresses out of a message for the log.
func redact(msg string) string {
	return addressPattern.ReplaceAllString(urlPattern.ReplaceAllString(msg, "<url>"), "<address>")
}

func (h *Hub) login(ctx context.Context, req LoginRequest) (res LoginResult, changed bool, err error) {
	entry := loginEntry(req)
	id := ""
	defer func() {
		msg := "login ended"
		if id == "" { // refused before an account was chosen: no start was logged
			msg = "login refused"
		}
		h.logOutcome(msg, []any{"entry", entry}, id, res, err)
	}()
	end, err := h.begin()
	if err != nil {
		return LoginResult{}, false, err
	}
	defer end()
	if h.isClosed() {
		return LoginResult{}, false, errClosed()
	}
	if req.Username == "" || req.Password == "" {
		return LoginResult{}, false, usage("a username and a password are required", "pass the username and the password (PCB_USERNAME, PCB_PASSWORD or the prompt)")
	}
	swept := h.sweepLocked()
	var a *hubAccount
	for _, b := range h.list() {
		if strings.EqualFold(knownAddress(b), req.Username) {
			a = b
			break
		}
	}
	if a == nil {
		a = addressless(h.list())
	}
	added := a == nil
	if added {
		if a, err = h.add(); err != nil {
			return LoginResult{}, swept, err
		}
	}
	id = a.id
	h.log().Info("login started", "entry", entry, "account", a.id, "add", added)
	fresh := added || freshDir(a.dir)
	res, err = a.local.Login(ctx, req)
	res, changed, err = h.settle(ctx, a, added, fresh, res, err)
	return res, swept || changed, err
}

// addressless is the only account of list signed out with no address,
// nil if there are none or several: an M5 account migrated signed out,
// whose state.json never had one (ruling R16; M5 held one account). An
// account whose state.json cannot be read, or that is logged in, is never
// one (ruling R37): a login into it would fail.
func addressless(list []*hubAccount) *hubAccount {
	var found *hubAccount
	for _, a := range list {
		if d := inspect(a); d.readable && d.st.AccountID == "" && d.address == "" {
			if found != nil {
				return nil
			}
			found = a
		}
	}
	return found
}

// knownAddress is a's address as inspect reads it, else, when a's
// state.json cannot be read, the username of its sealed account (ruling
// R37): the login of that address then reaches a and meets its fault,
// instead of adding a second account for the same Proton user.
func knownAddress(a *hubAccount) string {
	d := inspect(a)
	if d.readable || d.address != "" {
		return d.address
	}
	for _, acc := range sealedAccounts(a) {
		return acc.Username
	}
	return ""
}

// sealedAccounts is what a's sealed secrets hold when it is one account,
// nil otherwise or when they cannot be read. It opens them: only for an
// account whose state.json cannot be read.
func sealedAccounts(a *hubAccount) map[string]store.Account {
	accounts, err := a.local.secrets.Load()
	if err != nil || len(accounts) != 1 {
		return nil
	}
	return accounts
}

// freshDir reports whether the account directory dir never completed a login.
func freshDir(dir string) bool {
	st, err := store.LoadState(dir)
	return err == nil && neverLoggedIn(st)
}

// add makes a new account directory and its Local, not in the Hub yet.
func (h *Hub) add() (*hubAccount, error) {
	id, err := store.NewLocalID(func(id string) bool {
		h.mu.Lock()
		_, taken := h.accounts[id]
		h.mu.Unlock()
		return taken || exists(store.AccountDir(h.root, id)) || exists(store.AccountDir(h.root, id)+".migrating")
	})
	if err != nil {
		return nil, blocked("cannot draw a local account ID", "run the command again")
	}
	dir := store.AccountDir(h.root, id)
	if err := acl.MkdirAll(store.AccountsDir(h.root)); err != nil {
		return nil, blocked("cannot create "+store.AccountsDir(h.root), "make sure "+h.root+" is writable by this user")
	}
	if err := acl.Mkdir(dir); err != nil {
		return nil, blocked("cannot create the account directory "+dir, "make sure "+h.root+" is writable by this user")
	}
	l, err := h.newLocal(dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return &hubAccount{id: id, dir: dir, local: l}, nil
}

// settle applies the Hub's rules to what a's Login or SubmitTOTP answered.
// added: a is a new directory, not in the Hub yet; fresh: a had never
// completed a login. It reports whether the accounts changed.
func (h *Hub) settle(ctx context.Context, a *hubAccount, added, fresh bool, res LoginResult, err error) (LoginResult, bool, error) {
	if err != nil {
		switch {
		case added && a.local.waitingLogin() != nil:
			// A code given with the login was rejected: the login waits
			// for the next one.
			return LoginResult{}, h.insert(a), err
		case added:
			discard(a)
			h.log().Info("removed an add that never logged in", "account", a.id, "by", "failed-login")
		case fresh && abandoned(a):
			h.drop(a)
			h.log().Info("removed an add that never logged in", "account", a.id, "by", "failed-login")
			return LoginResult{}, true, err
		}
		return LoginResult{}, false, err
	}
	if res.AccountID != "" {
		if other := h.userAccount(res.AccountID, a); other != "" {
			// Ruling R12: the session this login opened is revoked, then
			// an add's directory goes. A logout that fails keeps the
			// directory: it holds the session's only tokens.
			out, lerr := a.local.Logout(context.WithoutCancel(ctx), LogoutRequest{})
			if lerr != nil {
				return LoginResult{}, added && h.insert(a), lerr
			}
			changed := false
			switch {
			case added:
				discard(a)
			case fresh:
				h.drop(a)
				changed = true
			}
			hint := "use that account, or remove it first (pcb account remove --account " + other + ")"
			if !out.Revoked {
				hint += "; pcb could not revoke the session this login opened: end the session in " + SessionsPage
			}
			return LoginResult{}, changed, mustAct("this Proton account is already added as "+other, hint)
		}
	}
	changed := fresh && res.State == StateReady
	if res.State == StateReady && h.clearStop(a) {
		changed = true
	}
	if added {
		if !h.insert(a) {
			return LoginResult{}, false, errClosed()
		}
		changed = true
	}
	res.Account = a.id
	return res, changed, nil
}

// userAccount is the address (else the local ID) of the account other than
// except whose Proton user is userID, "" if none. An account whose
// state.json cannot be read is its sealed account's user (ruling R37).
func (h *Hub) userAccount(userID string, except *hubAccount) string {
	for _, b := range h.list() {
		if b == except {
			continue
		}
		d := inspect(b)
		sealed := false
		if !d.readable {
			_, sealed = sealedAccounts(b)[userID]
		}
		if d.st.AccountID == userID || (d.held != nil && d.held.userID == userID) || sealed {
			if d.address != "" {
				return d.address
			}
			return b.id
		}
	}
	return ""
}

// SubmitTOTP finishes the login of the account selector names that waits
// for its 2FA code, with the rules of Login. An empty selector is the only
// account whose login waits for a code.
func (h *Hub) SubmitTOTP(ctx context.Context, selector, code string) (LoginResult, error) {
	res, changed, err := h.submitTOTP(ctx, selector, code)
	h.loops()
	h.notify(changed)
	return res, err
}

func (h *Hub) submitTOTP(ctx context.Context, selector, code string) (res LoginResult, changed bool, err error) {
	id := ""
	defer func() { h.logOutcome("login 2FA code", nil, id, res, err) }()
	end, err := h.begin()
	if err != nil {
		return LoginResult{}, false, err
	}
	defer end()
	a, err := h.pickWaiting(selector, "2FA code")
	if err != nil {
		return LoginResult{}, false, err
	}
	id = a.id
	fresh := freshDir(a.dir)
	res, err = a.local.SubmitTOTP(ctx, code)
	return h.settle(ctx, a, false, fresh, res, err)
}

// SubmitMailboxPassword finishes the login of the account selector names
// that waits for its mailbox password (a two-password account, after its
// 2FA code if it has one), with the rules of Login. A wrong password keeps
// the login held, up to its tries. An empty selector is the only account
// whose login waits. The password is never logged.
func (h *Hub) SubmitMailboxPassword(ctx context.Context, selector, password string) (LoginResult, error) {
	res, changed, err := h.submitMailboxPassword(ctx, selector, password)
	h.loops()
	h.notify(changed)
	return res, err
}

func (h *Hub) submitMailboxPassword(ctx context.Context, selector, password string) (res LoginResult, changed bool, err error) {
	id := ""
	defer func() { h.logOutcome("login mailbox password", nil, id, res, err) }()
	end, err := h.begin()
	if err != nil {
		return LoginResult{}, false, err
	}
	defer end()
	a, err := h.pickWaiting(selector, "mailbox password")
	if err != nil {
		return LoginResult{}, false, err
	}
	id = a.id
	fresh := freshDir(a.dir)
	res, err = a.local.SubmitMailboxPassword(ctx, password)
	return h.settle(ctx, a, false, fresh, res, err)
}

// pickWaiting is the account selector names, or the only one whose login
// waits; what names the step it waits for, in the refusal.
func (h *Hub) pickWaiting(selector, what string) (*hubAccount, error) {
	if h.isClosed() {
		return nil, errClosed()
	}
	list := h.list()
	if selector != "" {
		info, err := SelectAccount(lightInfos(list), selector)
		if err != nil {
			return nil, err
		}
		return byIDs(list, []AccountInfo{info})[0], nil
	}
	var waiting []*hubAccount
	for _, a := range list {
		if a.local.waitingLogin() != nil {
			waiting = append(waiting, a)
		}
	}
	switch len(waiting) {
	case 0:
		return nil, mustAct("no login is waiting for a "+what, "run pcb login first")
	case 1:
		return waiting[0], nil
	}
	return nil, severalAccounts(h.infos(waiting))
}

// SignOut signs the account out (Local.Logout): its session revoked, its
// secrets and event cache gone; its directory, address and CalDAV clients
// stay.
func (h *Hub) SignOut(ctx context.Context, selector string, req LogoutRequest) (LogoutResult, error) {
	res, err := h.signOut(ctx, selector, req)
	h.notify(err == nil)
	return res, err
}

func (h *Hub) signOut(ctx context.Context, selector string, req LogoutRequest) (LogoutResult, error) {
	h.ops.Lock()
	defer h.ops.Unlock()
	a, err := h.pick(selector)
	if err != nil {
		return LogoutResult{}, err
	}
	return a.local.Logout(ctx, req)
}

// AbandonLogin drops the login waiting for the account's 2FA code, if one
// does, and changes nothing else: an account that was ready keeps its
// stored session (a login flow abandoned on its 2FA step, review C I1).
func (h *Hub) AbandonLogin(ctx context.Context, selector string) error {
	h.ops.Lock()
	a, err := h.pick(selector)
	if err == nil {
		a.local.AbandonLogin(ctx)
	}
	h.ops.Unlock()
	h.notify(err == nil)
	return err
}

// Remove stops the account's serve loop and waits for its end (ruling
// R18), signs the account out, then deletes its directory. A sign-out it
// refuses leaves the account as it was, its loop started again.
func (h *Hub) Remove(ctx context.Context, selector string, req LogoutRequest) (AccountInfo, error) {
	info, changed, err := h.remove(ctx, selector, req)
	h.loops() // a removal Logout refused: its loop starts again
	h.notify(changed)
	return info, err
}

func (h *Hub) remove(ctx context.Context, selector string, req LogoutRequest) (AccountInfo, bool, error) {
	h.ops.Lock()
	defer h.ops.Unlock()
	a, err := h.pick(selector)
	if err != nil {
		return AccountInfo{}, false, err
	}
	pending := h.info(a).Pending
	var info AccountInfo
	gone, err := a.retire(func() error {
		if _, err := a.local.Logout(ctx, req); err != nil {
			return err
		}
		info = h.info(a)
		return nil
	})
	if !gone {
		return AccountInfo{}, false, err
	}
	h.mu.Lock()
	delete(h.accounts, a.id)
	h.mu.Unlock()
	by := req.By
	if by == "" {
		by = ByCLI
	}
	h.log().Info("account removed", "account", a.id, "pending", pending, "by", by)
	if err != nil {
		return info, true, blocked("the account is signed out but its directory could not be removed", "remove "+a.dir)
	}
	return info, true, nil
}

// switchOn is an adapter switch of a state.json: absent is on.
func switchOn(s *bool) bool { return s == nil || *s }

// mcpMode is the MCP switch of a state.json: off, else read-only when
// mcp_read_only says so, else read-write (every state.json before the
// read-only mode).
func mcpMode(st store.State) MCPMode {
	switch {
	case !switchOn(st.MCP):
		return MCPOff
	case st.MCPReadOnly:
		return MCPReadOnly
	}
	return MCPReadWrite
}

// SetCalDAV switches the account's CalDAV adapter, in its state.json. Off,
// CalDAV refuses the account's clients; while the Hub serves, the
// account's loop runs while either adapter is on (wantsLoop): a switch that
// leaves both off stops it (it returns once the loop ended), one that turns
// an adapter on starts it, with a pass at once. It is refused while a
// login of the account waits for its 2FA code (that login would write the
// switch back as it found it).
func (h *Hub) SetCalDAV(ctx context.Context, selector string, on bool) (AccountInfo, error) {
	return h.setSwitch(ctx, selector, "CalDAV", func(s *store.State) { s.CalDAV = &on })
}

// SetMCP sets the account's MCP mode, in its state.json, as SetCalDAV
// does the CalDAV switch. Off, the account is hidden from every MCP entry,
// whatever their grants, and its loop pauses only when CalDAV is off too;
// read-only, every agent's writes to it are refused. An unknown mode is a
// usage error that writes nothing.
func (h *Hub) SetMCP(ctx context.Context, selector string, mode MCPMode) (AccountInfo, error) {
	if !slices.Contains(MCPModes, mode) {
		return AccountInfo{}, usage(strconv.Quote(string(mode))+" is not an MCP mode", "use off, read-only or read-write")
	}
	return h.setSwitch(ctx, selector, "MCP", func(s *store.State) {
		on := mode != MCPOff
		s.MCP, s.MCPReadOnly = &on, mode == MCPReadOnly
	})
}

// SetAnswers sets the account's answers switch, in its state.json. Turning
// it on needs the account signed in and Proton to allow mail (one call to
// the mail settings, never the login's scope list): without mail it is a
// MustAct, with a Proton answer that is neither yes nor no it is Blocked,
// and either way nothing is written. Turning it off writes at once, the
// invites switch off with it (SetInvites needs answers), then ends the
// account's unfinished answers (Local.dropAnswers): an answer being given
// finishes first, so that this may last MaxWriteDuration, and goes on when
// ctx ends. If they cannot be ended the switch is off all the same, the
// error is Blocked, and a running Serve ends them itself.
func (h *Hub) SetAnswers(ctx context.Context, selector string, on bool) (AccountInfo, error) {
	if on {
		if err := h.needMail(ctx, selector, "send", "answering invitations stays off"); err != nil {
			return AccountInfo{}, err
		}
	}
	info, err := h.setSwitch(ctx, selector, "answers", func(s *store.State) { s.Answers, s.Invites = on, on && s.InvitesOn() })
	if err != nil || on {
		return info, err
	}
	a, err := h.pick(info.ID)
	if err != nil {
		return info, err
	}
	h.forgetNotTold(ctx, a)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), MaxWriteDuration)
	defer cancel()
	ctx, leave, err := a.enterLong(ctx) // an account being removed does not wait for it
	if err != nil {
		a.local.wakeAnswers()
		return info, err
	}
	defer leave()
	if err := a.local.dropAnswers(ctx, dropSwitchOff); err != nil {
		h.log().Warn("the answers switch is off but unfinished answers could not be ended", "account", a.id, "error_class", errorClass(err))
		return info, blocked("the answers switch is off, but unfinished answers could not be ended", "turn it off again; pcb serve ends them too")
	}
	return info, nil
}

// SetAliases sets the account's aliases switch, in its state.json: turning it
// on needs Proton to allow mail, as SetAnswers does (a MustAct without it,
// Blocked on a Proton answer that is neither yes nor no, nothing written
// either way). Turning it off writes at once and stops the reading at once;
// the events and the records stay, so that turning it on again goes on from
// where it stopped. It does not touch the answers switch: aliases on with
// answers off adds the events, which are read only.
func (h *Hub) SetAliases(ctx context.Context, selector string, on bool) (AccountInfo, error) {
	if on {
		if err := h.needMail(ctx, selector, "read", "invitations sent to your aliases stay off"); err != nil {
			return AccountInfo{}, err
		}
	}
	return h.setSwitch(ctx, selector, "aliases", func(s *store.State) { s.Aliases = on })
}

// SetInvites sets the account's invites switch, in its state.json: whether
// pcb emails the guests of the meetings the account organises. Turning it on
// needs the answers switch on (a Usage error otherwise: once pcb schedules, a
// calendar app sends neither replies nor invitations), then Proton to allow
// mail, as SetAnswers does; nothing is written when either fails. Turning it
// off writes at once, and forgets the guests an email did not reach, those of a
// save being sent too, without waiting for it, and the saves pcb stopped trying to
// finish. Of those in progress, one no email of which left ends as not sent, and
// another is finished, by a running Serve or the next.
func (h *Hub) SetInvites(ctx context.Context, selector string, on bool) (AccountInfo, error) {
	needAnswers := func() error {
		return usage("inviting guests needs the answers switch on", "turn answering on first: pcb account answers on")
	}
	if on {
		a, err := h.pick(selector)
		if err != nil {
			return AccountInfo{}, err
		}
		st, err := store.LoadState(a.dir)
		if err != nil {
			return AccountInfo{}, stateError(err)
		}
		if !st.Answers {
			return AccountInfo{}, needAnswers()
		}
		if err := h.needMail(ctx, selector, "send", "inviting guests stays off"); err != nil {
			return AccountInfo{}, err
		}
	}
	info, err := h.setSwitch(ctx, selector, "invites", func(s *store.State) { s.Invites = on && s.Answers })
	if err == nil && on && !info.Invites { // answers was turned off while Proton was asked
		return AccountInfo{}, needAnswers()
	}
	if err == nil && !on {
		if a, err := h.pick(info.ID); err == nil {
			h.forgetNotTold(ctx, a)
		}
	}
	return info, err
}

// forgetNotTold drops the guests of a's meetings whom an email did not reach, and
// the saves given up: the invites switch is off, so that no save tells them any
// more. If that fails they are not shown all the same while it stays off, and
// inviteLoop, which is woken for the saves in progress, tries again.
func (h *Hub) forgetNotTold(ctx context.Context, a *hubAccount) {
	defer a.local.wakeInvites()
	if err := a.local.dropNotTold(ctx); err != nil {
		h.log().Warn("the invites switch is off but the guests not told could not be forgotten", "account", a.id, "error_class", errorClass(err))
	}
}

// needMail is nil when Proton allows mail for the account: a MustAct when it
// does not, whose message says what pcb could not do (verb: send or read)
// and whose hint what stays off; Blocked when Proton does not say; the
// exit error itself when the account cannot be picked or is not signed in.
func (h *Hub) needMail(ctx context.Context, selector, verb, stays string) error {
	a, err := h.pick(selector)
	if err != nil {
		return err
	}
	ok, err := a.local.MailAvailable(ctx)
	switch {
	case err != nil:
		var ee *exitcode.Error
		if errors.As(err, &ee) {
			return err
		}
		return blocked("could not ask Proton whether it lets pcb "+verb+" email: "+err.Error(), "try again")
	case !ok:
		return mustAct("Proton does not let pcb "+verb+" email for this account", stays)
	}
	return nil
}

// TrustList returns the account's trusted members (issue #188), by email.
func (h *Hub) TrustList(ctx context.Context, selector string) ([]TrustedMemberView, error) {
	a, err := h.pick(selector)
	if err != nil {
		return nil, err
	}
	leave, err := a.enter()
	if err != nil {
		return nil, err
	}
	defer leave()
	return a.local.TrustList(ctx)
}

// TrustAdd adds or replaces a trusted member of the account (issue #188):
// the member's email and armored public key. The change takes effect at the
// next sign-in.
func (h *Hub) TrustAdd(ctx context.Context, selector, email, armoredKey string) (TrustedMemberView, error) {
	view, err := h.trustAdd(ctx, selector, email, armoredKey)
	h.notify(err == nil)
	return view, err
}

// trustAdd is TrustAdd's work under the account's gate; the caller notifies
// after it returns, as OnChange promises (outside the Hub's locks).
func (h *Hub) trustAdd(ctx context.Context, selector, email, armoredKey string) (TrustedMemberView, error) {
	a, err := h.pick(selector)
	if err != nil {
		return TrustedMemberView{}, err
	}
	leave, err := a.enter()
	if err != nil {
		return TrustedMemberView{}, err
	}
	defer leave()
	return a.local.TrustAdd(ctx, email, armoredKey)
}

// TrustRemove removes a trusted member of the account (issue #188) and
// answers the remaining list. The change takes effect at the next sign-in.
func (h *Hub) TrustRemove(ctx context.Context, selector, email string) ([]TrustedMemberView, error) {
	a, removed, err := h.trustRemove(ctx, selector, email)
	if !removed {
		return nil, err
	}
	h.notify(true) // the remove landed; a failed re-read below must not undo it
	leave, err := a.enter()
	if err != nil {
		return nil, err
	}
	defer leave()
	return a.local.TrustList(ctx)
}

// trustRemove is TrustRemove's work under the account's gate: it answers the
// account and whether the remove landed, so the caller can notify outside
// the gate before re-reading the list.
func (h *Hub) trustRemove(ctx context.Context, selector, email string) (*hubAccount, bool, error) {
	a, err := h.pick(selector)
	if err != nil {
		return nil, false, err
	}
	leave, err := a.enter()
	if err != nil {
		return nil, false, err
	}
	defer leave()
	if err := a.local.TrustRemove(ctx, email); err != nil {
		return nil, false, err
	}
	return a, true, nil
}

// TrustLookup fetches the member's public key from Proton's key server and
// returns its fingerprint, pinning nothing (issue #190): the sealed list is
// not touched. Like TrustList it runs under the account's gate, whose write
// side only removal takes.
func (h *Hub) TrustLookup(ctx context.Context, selector, email string) (TrustedKeyView, error) {
	a, err := h.pick(selector)
	if err != nil {
		return TrustedKeyView{}, err
	}
	leave, err := a.enter()
	if err != nil {
		return TrustedKeyView{}, err
	}
	defer leave()
	return a.local.TrustLookup(ctx, email)
}

// TrustFetch fetches the member's public key from Proton's key server and
// pins it only when its fingerprint matches confirm (issue #190). The
// change takes effect at the next sign-in; the caller notifies after the
// work returns, as OnChange promises (outside the Hub's locks).
func (h *Hub) TrustFetch(ctx context.Context, selector, email, confirm string) (TrustedMemberView, error) {
	view, err := h.trustFetch(ctx, selector, email, confirm)
	h.notify(err == nil)
	return view, err
}

// trustFetch is TrustFetch's work under the account's gate, as trustAdd is
// TrustAdd's.
func (h *Hub) trustFetch(ctx context.Context, selector, email, confirm string) (TrustedMemberView, error) {
	a, err := h.pick(selector)
	if err != nil {
		return TrustedMemberView{}, err
	}
	leave, err := a.enter()
	if err != nil {
		return TrustedMemberView{}, err
	}
	defer leave()
	return a.local.TrustAddFetched(ctx, email, confirm)
}

// Answers is the account's answers switch and its activity, newest first
// (Local.AnswersView); a sealed log that cannot be read is an error.
func (h *Hub) Answers(ctx context.Context, selector string) (AnswersView, error) {
	a, err := h.pick(selector)
	if err != nil {
		return AnswersView{}, err
	}
	leave, err := a.enter()
	if err != nil {
		return AnswersView{}, err
	}
	defer leave()
	return a.local.AnswersView(ctx)
}

// setSwitch writes an adapter switch (set) of the account into its
// state.json, then makes the loops match.
func (h *Hub) setSwitch(ctx context.Context, selector, adapter string, set func(*store.State)) (AccountInfo, error) {
	info, err := h.writeSwitch(ctx, selector, adapter, set)
	h.loops()
	h.notify(err == nil)
	return info, err
}

func (h *Hub) writeSwitch(ctx context.Context, selector, adapter string, set func(*store.State)) (AccountInfo, error) {
	h.ops.Lock()
	defer h.ops.Unlock()
	a, err := h.pick(selector)
	if err != nil {
		return AccountInfo{}, err
	}
	if a.local.waitingLogin() != nil {
		return AccountInfo{}, mustAct("a login of this account waits for its 2FA code", "finish it (pcb login resume) or let it expire, then switch "+adapter+" again")
	}
	if _, err := store.LoadState(a.dir); err != nil {
		return AccountInfo{}, stateError(err)
	}
	if err := store.UpdateStateContext(ctx, a.dir, func(s *store.State) error {
		set(s)
		return nil
	}); err != nil {
		return AccountInfo{}, a.local.stateWriteError(err)
	}
	return h.info(a), nil
}

// Close closes every account's Local, aborting the logins waiting for a
// code. It is idempotent; the Hub then refuses its calls.
func (h *Hub) Close() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	list := make([]*hubAccount, 0, len(h.accounts))
	for _, a := range h.accounts {
		list = append(list, a)
	}
	clear(h.accounts)
	h.mu.Unlock()
	for _, a := range list {
		_ = a.local.Close()
	}
	return nil
}

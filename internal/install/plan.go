package install

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/Barben360/proton-calendar-bridge/internal/config"
	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/paths"
	"github.com/Barben360/proton-calendar-bridge/internal/runkey"
	"github.com/Barben360/proton-calendar-bridge/internal/shellquote"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// Step actions.
const (
	ActionCreate = "create"
	ActionUpdate = "update"
	ActionKeep   = "keep"
	ActionRun    = "run"
	ActionRemove = "remove"
	ActionSkip   = "skip"
	// ActionUnknown is a step a plan made without root could not inspect
	// (M5-R4). Apply refuses it.
	ActionUnknown = "unknown"
)

// Step kinds.
const (
	KindDir     = "dir"
	KindFile    = "file"
	KindCommand = "command"
	KindUser    = "user"
	KindLogout  = "logout"
	// KindKeyring is the state's "pcb sealing key" item in the desktop
	// keyring (ruling R13); its Path is the state directory it belongs to.
	KindKeyring = "keyring"
	// KindAutostart is pcb-ui's Run value in the Windows registry; its
	// Path names it.
	KindAutostart = "autostart"
)

// Step is one thing an install or uninstall does, or would do. Paths are
// as on the host (without Root).
type Step struct {
	Action  string `json:"action"`
	Kind    string `json:"kind"`
	Path    string `json:"path,omitempty"`
	Command string `json:"command,omitempty"`
	Mode    string `json:"mode,omitempty"`
	Owner   string `json:"owner,omitempty"`
	Note    string `json:"note,omitempty"`

	content []byte     // a file to create or update: what to write
	fixOnly bool       // an update of the owner and mode only (an existing config.toml)
	dirs    paths.Dirs // a logout step: the directories to log out on
}

// String is the step's line in a plan:
// "<action> <kind> <path|command> [<mode> <owner>] [— note]".
func (s Step) String() string {
	parts := []string{s.Action, s.Kind}
	if s.Path != "" {
		parts = append(parts, s.Path)
	}
	if s.Command != "" {
		parts = append(parts, s.Command)
	}
	if s.Mode != "" {
		parts = append(parts, s.Mode)
	}
	if s.Owner != "" {
		parts = append(parts, s.Owner)
	}
	line := strings.Join(parts, " ")
	if s.Note != "" {
		line += " — " + s.Note
	}
	return line
}

// Request is what to install.
type Request struct {
	Scope Scope
}

// UninstallRequest is what to remove. DeleteData also removes the config
// and state directories, after a logout (M5-P19).
type UninstallRequest struct {
	Scope      Scope
	DeleteData bool
}

// useradd creates the system user of a --system install.
const useradd = "useradd --system --user-group --home-dir " + SystemStateDir + " --no-create-home --shell /usr/sbin/nologin " + SystemUser

// systemOwner owns the system install's directories and config.
const systemOwner = SystemUser + ":" + SystemUser

// needsRootToInspect is the note of an ActionUnknown step.
const needsRootToInspect = "needs root to inspect"

// Plan lists the steps of an install, comparing what exists with what
// should: running it twice gives only keep steps and reloads nothing. It
// changes nothing, so it needs no root (M5-R4): what only root can read is
// an ActionUnknown step. Only a user scope as root is refused (exit 2).
func Plan(_ context.Context, h Host, req Request) ([]Step, error) {
	if err := checkScope(h, req.Scope, "install"); err != nil {
		return nil, err
	}
	if req.Scope == ScopeSystem {
		return planSystem(h)
	}
	return planUser(h)
}

// checkScope refuses an unknown scope and a user scope as root.
func checkScope(h Host, s Scope, command string) error {
	switch s {
	case ScopeUser:
		if h.Euid() == 0 {
			return &exitcode.Error{Code: exitcode.Usage, Err: fmt.Errorf("pcb %s --user refuses to run as root", command),
				Hint: "use --system"}
		}
	case ScopeSystem:
	default:
		return &exitcode.Error{Code: exitcode.Usage, Err: fmt.Errorf("unknown scope %q", s)}
	}
	return nil
}

// NeedsRoot refuses to apply a system plan as anyone but root (exit 10).
func NeedsRoot(h Host, s Scope, command string) error {
	if s == ScopeSystem && h.Euid() != 0 {
		return &exitcode.Error{Code: exitcode.MustAct, Err: fmt.Errorf("pcb %s --system needs root", command),
			Hint: "sudo pcb " + command + " --system"}
	}
	return nil
}

// RootNote ends a system plan made without root.
func RootNote(command string) string {
	return "applying it needs root (sudo pcb " + command + " --system)"
}

func blocked(err error, hint string) error {
	return &exitcode.Error{Code: exitcode.Blocked, Err: err, Hint: hint}
}

func planUser(h Host) ([]Step, error) {
	dirs, err := paths.Resolve(h.Env)
	if err != nil {
		return nil, blocked(err, "set HOME, or PCB_CONFIG_DIR and PCB_STATE_DIR, to absolute paths")
	}
	unitDir, err := UserUnitDir(h)
	if err != nil {
		return nil, blocked(err, "set HOME to your home directory")
	}
	exe, err := h.Executable()
	if err != nil {
		return nil, blocked(fmt.Errorf("cannot locate the running pcb binary: %w", err), "run pcb from its installed path")
	}
	params := UnitParams{Exec: exe, ConfigDir: dirs.Config, StateDir: dirs.State}
	if err := checkUnitParams(params); err != nil {
		// A person picks other paths: exit 10, a plan included (ux Minor).
		return nil, &exitcode.Error{Code: exitcode.MustAct, Err: err, Hint: "set PCB_CONFIG_DIR and PCB_STATE_DIR, or move the binary, to such paths"}
	}
	return planFiles(h, []fileSpec{
		{kind: KindDir, path: dirs.Config, mode: 0o700},
		{kind: KindDir, path: dirs.State, mode: 0o700},
		{kind: KindFile, path: config.Path(dirs), mode: 0o600, content: DefaultConfig(), createOnly: true},
		{kind: KindDir, path: unitDir},
		{kind: KindFile, path: filepath.Join(unitDir, UnitName), mode: 0o644, content: UserUnit(params), unit: true},
	}, ScopeUser, nil)
}

func planSystem(h Host) ([]Step, error) {
	exe, err := h.Executable()
	if err != nil {
		return nil, blocked(fmt.Errorf("cannot locate the running pcb binary: %w", err), "run pcb from its installed path")
	}
	bin, err := os.ReadFile(h.Path(exe))
	if err != nil {
		return nil, blocked(fmt.Errorf("cannot read the running pcb binary: %w", err), "run pcb from its installed path")
	}
	_, _, ok, err := h.LookupUser(SystemUser)
	if err != nil {
		return nil, blocked(fmt.Errorf("look up the user %s: %w", SystemUser, err), "")
	}
	first := Step{Action: ActionRun, Kind: KindUser, Command: useradd}
	if ok {
		first = Step{Action: ActionSkip, Kind: KindUser, Command: useradd, Note: "the user " + SystemUser + " exists"}
	}
	params := UnitParams{Exec: SystemBinary, ConfigDir: SystemConfigDir, StateDir: SystemStateDir}
	return planFiles(h, []fileSpec{
		{kind: KindDir, path: SystemConfigDir, mode: 0o700, owner: systemOwner},
		{kind: KindDir, path: SystemStateDir, mode: 0o700, owner: systemOwner},
		{kind: KindFile, path: filepath.Join(SystemConfigDir, "config.toml"), mode: 0o600, owner: systemOwner, content: DefaultConfig(), createOnly: true},
		{kind: KindFile, path: SystemBinary, mode: 0o755, owner: "root", content: bin, restart: true},
		{kind: KindFile, path: SystemUnitPath, mode: 0o644, content: SystemUnit(params), unit: true},
	}, ScopeSystem, []Step{first})
}

// fileSpec is a directory or file an install wants.
type fileSpec struct {
	kind       string
	path       string
	mode       fs.FileMode // 0: not managed
	owner      string      // "": not managed
	content    []byte
	createOnly bool // its content is never updated once it exists (config.toml)
	unit       bool // the unit: daemon-reload when created or updated
	restart    bool // the service runs it: restart when updated
}

// planFiles compares each spec with the host, then adds the systemctl
// steps: daemon-reload only when the unit was created or updated, enable
// --now always, restart only when the unit (or the system binary it runs)
// was updated: a running service keeps the old one until then.
func planFiles(h Host, specs []fileSpec, s Scope, steps []Step) ([]Step, error) {
	reloads, restarts := false, false
	for _, sp := range specs {
		st, err := planFile(h, sp)
		if err != nil {
			return nil, err
		}
		reloads = reloads || sp.unit && st.Action != ActionKeep
		restarts = restarts || (sp.unit || sp.restart) && st.Action == ActionUpdate
		steps = append(steps, st)
	}
	reload := Step{Action: ActionRun, Kind: KindCommand, Command: strings.Join(Systemctl(s, "daemon-reload"), " ")}
	if !reloads {
		reload.Action, reload.Note = ActionSkip, "the unit is unchanged"
	}
	enable := Step{Action: ActionRun, Kind: KindCommand, Command: strings.Join(Systemctl(s, "enable", "--now", UnitName), " ")}
	restart := Step{Action: ActionRun, Kind: KindCommand, Command: strings.Join(Systemctl(s, "restart", UnitName), " ")}
	if !restarts {
		restart.Action, restart.Note = ActionSkip, "the unit was not updated"
		if s == ScopeSystem {
			restart.Note = "neither the unit nor the binary was updated"
		}
	}
	return append(steps, reload, enable, restart), nil
}

func planFile(h Host, sp fileSpec) (Step, error) {
	st := Step{Action: ActionCreate, Kind: sp.kind, Path: sp.path, Owner: sp.owner, content: sp.content}
	if sp.mode != 0 {
		st.Mode = fmt.Sprintf("%04o", sp.mode)
	}
	unknown := func() (Step, error) {
		st.Action, st.Note, st.content = ActionUnknown, needsRootToInspect, nil
		return st, nil
	}
	p := h.Path(sp.path)
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return st, nil
	case errors.Is(err, fs.ErrPermission):
		return unknown()
	case err != nil:
		return Step{}, blocked(err, "")
	case sp.createOnly && fi.Mode()&fs.ModeSymlink != 0:
		st.Action, st.Note, st.content = ActionKeep, "a symlink: kept as it is, owner and mode unchecked", nil
		return st, nil
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		if fi, err = os.Stat(p); err != nil {
			return Step{}, blocked(err, "")
		}
	}
	same := sp.mode == 0 || fi.Mode().Perm() == sp.mode
	switch {
	case sp.kind == KindDir:
		if !fi.IsDir() {
			return Step{}, blocked(fmt.Errorf("%s exists and is not a directory", sp.path), "move it away, then run the command again")
		}
	case !fi.Mode().IsRegular():
		return Step{}, blocked(fmt.Errorf("%s exists and is not a regular file", sp.path), "move it away, then run the command again")
	case !sp.createOnly:
		cur, err := os.ReadFile(p)
		if errors.Is(err, fs.ErrPermission) {
			return unknown()
		}
		if err != nil {
			return Step{}, blocked(err, "")
		}
		same = same && bytes.Equal(cur, sp.content)
	}
	owned, err := ownedBy(h, fi, sp.owner)
	if err != nil {
		return Step{}, err
	}
	switch {
	case same && owned:
		st.Action, st.content = ActionKeep, nil
		if sp.createOnly {
			st.Note = "an existing config is never overwritten"
		}
	case sp.createOnly:
		// M8: the content stays, the owner and mode are put right.
		if err := singleLink(sp.path, fi); err != nil {
			return Step{}, blocked(err, "remove the other links, or move the file away, then run the command again")
		}
		st.Action, st.content, st.fixOnly = ActionUpdate, nil, true
		st.Note = "content kept: owner and mode put right"
	default:
		st.Action = ActionUpdate
	}
	return st, nil
}

// ownedBy reports whether fi belongs to owner ("user" or "user:group",
// the group being the user's own). Off Unix ownership is not checked.
func ownedBy(h Host, fi fs.FileInfo, owner string) (bool, error) {
	if owner == "" {
		return true, nil
	}
	fuid, fgid, known := fileOwner(fi)
	if !known {
		return true, nil
	}
	name, _, _ := strings.Cut(owner, ":")
	uid, gid, ok, err := h.LookupUser(name)
	if err != nil {
		return false, blocked(fmt.Errorf("look up the user %s: %w", name, err), "")
	}
	return ok && uid == fuid && gid == fgid, nil
}

// PlanUninstall lists the steps that remove the service (M5-P19): disable
// and stop it, remove the unit, reload; then, with DeleteData, log out and
// delete the config and state directories (and the pcb user of a system
// install). The directories are resolved once, here (ScopeDirs): the
// logout step carries them. It changes nothing and needs no root (M5-R4).
func PlanUninstall(ctx context.Context, h Host, req UninstallRequest) ([]Step, error) {
	if err := checkScope(h, req.Scope, "uninstall"); err != nil {
		return nil, err
	}
	unit, err := UnitPath(h, req.Scope)
	if err != nil {
		return nil, blocked(err, "set HOME to your home directory")
	}
	dirs, dirsErr := ScopeDirs(ctx, h, req.Scope)
	installed := exists(h, unit)
	if dirsErr != nil && req.DeleteData {
		if !installed && req.Scope == ScopeUser {
			// No unit, so no service directories: the person meant this
			// session's (pcb-ui), which the run without --user deletes.
			return nil, &exitcode.Error{Code: exitcode.MustAct,
				Err:  fmt.Errorf("--delete-data deletes only the directories %s runs with, and it is not installed", UnitName),
				Hint: "to delete this session's directories (pcb-ui), run pcb uninstall --delete-data without --user"}
		}
		return nil, unreadableDirs(h, dirsErr)
	}
	steps := []Step{
		{Action: ActionRun, Kind: KindCommand, Command: strings.Join(Systemctl(req.Scope, "disable", "--now", UnitName), " ")},
		{Action: ActionRemove, Kind: KindFile, Path: unit},
		{Action: ActionRun, Kind: KindCommand, Command: strings.Join(Systemctl(req.Scope, "daemon-reload"), " ")},
	}
	if !installed {
		for i := range steps {
			steps[i].Action, steps[i].Note = ActionSkip, "no unit"
		}
	}
	switch {
	case req.DeleteData:
		more, err := planDeleteData(h, req.Scope, dirs)
		if err != nil {
			return nil, err
		}
		steps = append(steps, more...)
	case dirsErr == nil:
		for _, d := range []string{dirs.Config, dirs.State} {
			if exists(h, d) {
				steps = append(steps, Step{Action: ActionKeep, Kind: KindDir, Path: d, Note: "kept: pcb uninstall --delete-data removes it"})
			}
		}
	}
	if req.Scope == ScopeSystem && exists(h, SystemBinary) {
		steps = append(steps, Step{Action: ActionKeep, Kind: KindFile, Path: SystemBinary, Note: "kept " + SystemBinary + ": rm it if unused"})
	}
	return steps, nil
}

// AutostartNote is the note of the step removing pcb-ui's autostart entry.
const AutostartNote = "pcb-ui's autostart entry"

// AutostartStep is the step removing pcb-ui's Run value (Windows), skipped
// when absent. keepWhy, when set, keeps a present value instead, saying why
// in the note: the value carries no environment and names one executable,
// so it is not this invocation's to delete.
func AutostartStep(present bool, keepWhy string) Step {
	st := Step{Action: ActionRemove, Kind: KindAutostart, Path: `HKCU\` + runkey.KeyPath + `\` + runkey.Value, Note: AutostartNote}
	switch {
	case !present:
		st.Action, st.Note = ActionSkip, "absent"
	case keepWhy != "":
		st.Action, st.Note = ActionKeep, AutostartNote+" "+keepWhy+": kept"
	}
	return st
}

// PlanDeleteDesktop lists the steps of pcb uninstall --delete-data where no
// service is installed (pcb-ui, or pcb run by hand; live 2026-11-13, F10):
// a logout, then the config and state directories dirs (those this
// invocation resolves; only directories named pcb, as for a service), the
// state's keyring item, and pcb-ui's autostart entry autostart when it is
// there. The entry carries no environment, so it starts pcb-ui on the
// default directories: it is removed only when ours (dirs.State is the
// default state), else kept with a note. No systemctl. It changes nothing.
func PlanDeleteDesktop(h Host, dirs paths.Dirs, autostart string, ours bool) ([]Step, error) {
	steps, err := planDeleteData(h, "", dirs)
	if err != nil {
		return nil, err
	}
	if st := AutostartFileStep(h, autostart, ours); st.Action != ActionSkip {
		steps = append(steps, st)
	}
	return steps, nil
}

// AutostartFileStep is the step removing pcb-ui's autostart entry where it is
// a file (Linux, macOS), skipped when absent and kept when it is not ours, as
// PlanDeleteDesktop says.
func AutostartFileStep(h Host, autostart string, ours bool) Step {
	st := Step{Action: ActionRemove, Kind: KindFile, Path: autostart, Note: AutostartNote}
	switch {
	case autostart == "" || !exists(h, autostart):
		st.Action, st.Note = ActionSkip, "absent"
	case !ours:
		st.Action, st.Note = ActionKeep, AutostartNote+" starts pcb-ui on the default directories, not these: kept"
	}
	return st
}

// StateRemoved reports whether steps remove the state directory state.
func StateRemoved(steps []Step, state string) bool {
	for _, st := range steps {
		if st.Action == ActionRemove && st.Kind == KindDir && st.Path == state {
			return true
		}
	}
	return false
}

// unreadableDirs refuses --delete-data when the service's directories are
// unknown (M5-R6): never guess them from the caller's environment. It
// names this shell's directories only for the person to check.
func unreadableDirs(h Host, cause error) error {
	err := fmt.Errorf("--delete-data deletes only the directories %s runs with, and they cannot be read: %w", UnitName, cause)
	hint := "delete pcb's directories yourself"
	if d, rerr := paths.Resolve(h.Env); rerr == nil {
		hint += " (this shell's would be " + d.Config + " and " + d.State + ")"
	}
	return &exitcode.Error{Code: exitcode.MustAct, Err: err, Hint: hint}
}

// removableName is the only directory name --delete-data removes (M5-R5):
// the XDG defaults, /etc/pcb and /var/lib/pcb all end in it.
const removableName = "pcb"

func planDeleteData(h Host, s Scope, dirs paths.Dirs) ([]Step, error) {
	logout := Step{Action: ActionRun, Kind: KindLogout, Path: dirs.State, Note: "revoke the Proton session, best effort", dirs: dirs}
	if !exists(h, dirs.State) {
		logout.Action, logout.Note = ActionSkip, "no state directory"
	}
	steps := []Step{logout}
	keyFile, keyErr := configuredKeyFile(h, dirs)
	stateRemoved := false
	for _, d := range []string{dirs.Config, dirs.State} {
		st := Step{Action: ActionRemove, Kind: KindDir, Path: d}
		switch {
		case !exists(h, d):
			st.Action, st.Note = ActionSkip, "absent"
		case filepath.Base(d) != removableName:
			// PCB_*_DIR are used verbatim (M5-P1): never wipe a directory
			// that may hold more than pcb's files.
			st.Action, st.Note = ActionKeep, "not removed: only a directory named "+removableName+" is deleted; to delete it: rm -r -- "+shellquote.Quote(d)
		case d == dirs.Config && errors.Is(keyErr, fs.ErrPermission):
			st.Note = "config.toml " + needsRootToInspect + ": a key_file it names elsewhere is not removed"
		case d == dirs.Config && keyErr != nil:
			st.Note = "config.toml is unreadable: a key_file it names elsewhere is not removed"
		}
		if d == dirs.State && st.Action == ActionRemove {
			stateRemoved = true
		}
		steps = append(steps, st)
	}
	if stateRemoved {
		if st, ok := keyringStep(h, dirs.State); ok {
			steps = append(steps, st)
		}
	}
	if keyFile != "" && !within(keyFile, dirs.Config) && !within(keyFile, dirs.State) && exists(h, keyFile) {
		steps = append(steps, Step{Action: ActionKeep, Kind: KindFile, Path: keyFile,
			Note: "the key_file lies outside the config directory: kept, delete it if unused"})
	}
	if s == ScopeSystem {
		_, _, ok, err := h.LookupUser(SystemUser)
		if err != nil {
			return nil, blocked(fmt.Errorf("look up the user %s: %w", SystemUser, err), "")
		}
		del := Step{Action: ActionRun, Kind: KindUser, Command: "userdel " + SystemUser}
		if !ok {
			del.Action, del.Note = ActionSkip, "no user "+SystemUser
		}
		steps = append(steps, del)
	}
	return steps, nil
}

// keyringStep is the removal of the state's keyring item when layout.json
// records the secret-service sealer (ruling R13), after the directory: the
// data goes first, so a failed removal of the directory keeps the key that
// opens it. A layout that cannot be read is a keep step saying so. A state
// directory that is kept keeps its key too (the caller plans none then).
func keyringStep(h Host, state string) (Step, bool) {
	info, err := store.ReadLayout(h.Path(state))
	switch {
	case err != nil:
		return Step{Action: ActionKeep, Kind: KindKeyring, Path: state,
			Note: "layout.json cannot be read (" + err.Error() + "): a desktop keyring item of this state, if any, is not removed; " + keyringByHand(h.Path(state))}, true
	case info.Sealer != sealerSecretService:
		return Step{}, false
	}
	return Step{Action: ActionRemove, Kind: KindKeyring, Path: state, Note: "the \"" + keyringItemLabel + "\" item of this state in the desktop keyring"}, true
}

// The keyring item pcb seals a state with (seal.SecretService).
const (
	keyringItemLabel    = "pcb sealing key"
	sealerSecretService = "secret-service"
)

// keyringByHand says how to delete the state's item without pcb.
func keyringByHand(state string) string {
	if runtime.GOOS == "darwin" {
		return "delete the item \"" + keyringItemLabel + "\" (account " + state + ") by hand in Keychain Access"
	}
	return "delete the item \"" + keyringItemLabel + "\" (application pcb, state " + state + ") by hand in Seahorse (Passwords and Keys)"
}

// configuredKeyFile is the key_file of the scope's config.toml (a host
// path), or why config.toml cannot be loaded.
func configuredKeyFile(h Host, dirs paths.Dirs) (string, error) {
	cfg, err := config.Load(h.Path(config.Path(dirs)), dirs)
	if err != nil {
		return "", err
	}
	return filepath.Clean(cfg.Secrets.KeyFile), nil
}

// within reports whether p is dir or lies under it.
func within(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// RemovedDirs are the directories steps delete.
func RemovedDirs(steps []Step) []string {
	var out []string
	for _, st := range steps {
		if st.Action == ActionRemove && st.Kind == KindDir {
			out = append(out, st.Path)
		}
	}
	return out
}

// restartHint tells a user install that left the unit as it was that the
// running service keeps the binary it started with (M5 review M5): pcb
// cannot tell cleanly whether the binary was rebuilt, so the hint shows
// whenever the service is active.
const restartHint = "pcb service restart   (only if you rebuilt pcb: the running service keeps the binary it started with)"

// Next lists what to run after an install: enabling linger (when loginctl
// does not say it is on), then login, which creates the CalDAV client
// default (decision 0013), and client show, which prints it; for a
// user install whose unit was kept while the service runs, the restart
// hint first.
func Next(ctx context.Context, h Host, s Scope, steps []Step) []string {
	if s == ScopeSystem {
		run := "sudo -u " + SystemUser + " env PCB_CONFIG_DIR=" + SystemConfigDir + " PCB_STATE_DIR=" + SystemStateDir + " " + SystemBinary
		return []string{run + " login", run + " client show"}
	}
	var next []string
	if unitKept(steps) {
		if st, err := Show(ctx, h, s); err == nil && st.ActiveState == "active" {
			next = append(next, restartHint)
		}
	}
	name := strconv.Itoa(h.Euid())
	if h.UserName != nil {
		if n, err := h.UserName(h.Euid()); err == nil && n != "" {
			name = n
		}
	}
	out, code, err := h.Run.Output(ctx, "loginctl", "show-user", name, "-p", "Linger")
	if err != nil || code != 0 || strings.TrimSpace(string(out)) != "Linger=yes" {
		next = append(next, "loginctl enable-linger "+name)
	}
	return append(next, "pcb login", "pcb client show")
}

// unitKept reports whether steps leave the unit as it was (no reload).
func unitKept(steps []Step) bool {
	for _, st := range steps {
		if st.Kind == KindCommand && strings.HasSuffix(st.Command, " daemon-reload") {
			return st.Action == ActionSkip
		}
	}
	return false
}

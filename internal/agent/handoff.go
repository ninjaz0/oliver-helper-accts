package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

// Phases of an update. Together with the program that is installed they say all
// there is to know, whatever has interrupted the update. The table with every
// combination is in docs/auto-update/states.md.
const (
	UpdatePrepared = "prepared" // the Core has stopped changing things
	UpdateReady    = "ready"    // all old processes were told to end, the installer may exchange the programs
	UpdateTrial    = "trial"    // the new program works. The old one is kept until it has done so for a while
	UpdateUndo     = "undo"     // the old program has to come back
)

// UpdateRecord contains no account material. The files of an update lie next to
// the application, so that each of them gets there with one rename.
type UpdateRecord struct {
	HostPID      int    `json:"hostPid"`
	HelperPID    int    `json:"helperPid"` // the process that holds the state lock, HostPID if it is the same
	InstallerPID int    `json:"installerPid,omitempty"`
	App          string `json:"app"`
	Stage        string `json:"stage"` // the new program before the exchange
	Kept         string `json:"kept"`  // the old program after the exchange, may be the same as Stage
	FromBuild    int    `json:"fromBuild"`
	FromVersion  string `json:"fromVersion"`
	Build        int    `json:"build"`
	Version      string `json:"version"`
	Nonce        string `json:"nonce"`
	Phase        string `json:"phase"`
	Reason       string `json:"reason,omitempty"` // why it is undone
	Again        bool   `json:"again,omitempty"`  // that was not the fault of the new program, try again later
	Reopen       bool   `json:"reopen,omitempty"` // a window was open
	// CoreWorked: the old program could use the state on disk. Only then the new
	// one has to be able to as well.
	CoreWorked bool `json:"coreWorked,omitempty"`
	// Fingerprints of the old program and of the new one as it was signed.
	Original string `json:"original,omitempty"`
	Next     string `json:"next,omitempty"`
	Starts   int    `json:"starts,omitempty"` // of the new program that did not end in order
	Undos    int    `json:"undos,omitempty"`  // attempts to go back
	// At is when the update began, or when it began to go back. Process numbers
	// mean nothing long after that, other programs get them.
	At time.Time `json:"at"`
}

var updatePhases = []string{UpdatePrepared, UpdateReady, UpdateTrial, UpdateUndo}

func (r UpdateRecord) valid() bool {
	return r.HelperPID > 0 && r.HostPID > 0 && filepath.IsAbs(r.App) && r.Build > r.FromBuild && r.FromBuild > 0 && r.Nonce != "" &&
		r.Stage == StagePath(r.App, r.Build) && (r.Kept == r.Stage || r.Kept == KeptPath(r.App, r.Build)) && slices.Contains(updatePhases, r.Phase)
}

func (r UpdateRecord) Save(dir string) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return writeUpdateFile(filepath.Join(dir, "update-handoff.json"), b)
}

// The installer and the program read and write the files of an update at the same
// time. So each one is replaced with one rename: whoever reads finds the old
// content or the new one. atomicWriteFile keeps the permissions of a file that
// belongs to somebody else, and on Windows that leaves a moment without a file.
func writeUpdateFile(path string, data []byte) error {
	return publishFile(path, data, 0600, renameFile)
}

// readUpdateFile returns nil if there is no such file. One that somebody else
// keeps to himself for a moment is there.
func readUpdateFile(path string) ([]byte, error) {
	for until := time.Now().Add(updateFilePatience); ; time.Sleep(10 * time.Millisecond) {
		b, err := readOptionalFile(path)
		if err == nil || !fileInUse(err) || time.Now().After(until) {
			return b, err
		}
	}
}

const updateFilePatience = time.Second

func ClearUpdateRecord(dir string) error {
	for until := time.Now().Add(updateFilePatience); ; time.Sleep(10 * time.Millisecond) {
		err := removeFile(filepath.Join(dir, "update-handoff.json"))
		if err == nil || !fileInUse(err) || time.Now().After(until) {
			return err
		}
	}
}
func ReadUpdateRecord(dir string) (*UpdateRecord, error) {
	b, err := readUpdateFile(filepath.Join(dir, "update-handoff.json"))
	if err != nil || b == nil {
		return nil, err
	}
	var r UpdateRecord
	if json.Unmarshal(b, &r) != nil || !r.valid() {
		return nil, errors.New("更新记录无效，请检查安装")
	}
	return &r, nil
}

// Writers must check the journal under agent.lock before any local recovery.
// While an update runs, only the program that it is about to leave installed may
// write: the new one has to show that it can, the old one goes on after an undo.
func checkUpdateJournal(dir string) error {
	r, err := ReadUpdateRecord(dir)
	if err == nil && r == nil {
		return nil
	}
	if err == nil {
		switch own, _ := strconv.Atoi(Build); r.Phase {
		case UpdateReady:
			if own == r.Build {
				return nil
			}
		case UpdateTrial:
			return nil
		case UpdateUndo:
			if own == r.FromBuild {
				return nil
			}
		}
	}
	return errors.New("更新交接未完成，请打开 Oliver ACCTS 修复")
}

// StagePath is where the program of a build waits next to the installed one.
func StagePath(app string, build int) string {
	dir, name := filepath.Split(app)
	ext := filepath.Ext(name)
	return filepath.Join(dir, "."+strings.TrimSuffix(name, ext)+".update-"+strconv.Itoa(build)+ext)
}

// KeptPath is where a copy of the installed program waits, on systems that can
// not exchange two programs at once.
func KeptPath(app string, build int) string {
	p := StagePath(app, build)
	ext := filepath.Ext(p)
	return strings.TrimSuffix(p, ext) + ".old" + ext
}

// Fingerprint identifies a program by its content: a file, or a folder with all
// files, their names and their modes.
func Fingerprint(program string) (string, error) {
	fi, err := os.Lstat(program)
	if err != nil {
		return "", err
	}
	if fi.Mode().IsRegular() {
		sum, _, err := update.HashFile(program)
		return sum, err
	}
	if !fi.IsDir() {
		return "", errors.New("应用安装位置无效")
	}
	var lines []string
	err = filepath.WalkDir(program, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(program, p)
		rel = filepath.ToSlash(rel)
		if d.Type()&fs.ModeSymlink != 0 {
			to, err := os.Readlink(p)
			lines = append(lines, fmt.Sprintf("%q -> %q", rel, to))
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		sum, _, err := update.HashFile(p)
		lines = append(lines, fingerprintLine(rel, uint32(info.Mode().Perm()), sum))
		return err
	})
	return fingerprintOf(lines), err
}

func fingerprintLine(path string, mode uint32, sum string) string {
	return fmt.Sprintf("%q %o %s", path, mode, sum)
}

func fingerprintOf(lines []string) string {
	slices.Sort(lines)
	return sha256Hex([]byte(strings.Join(lines, "\n")))
}

// ReleaseFingerprint is the Fingerprint that a program has if it is exactly what
// was signed.
func ReleaseFingerprint(goos string, b *update.BundleRelease) string {
	if goos == "windows" {
		return b.Files[0].SHA256
	}
	lines := make([]string, 0, len(b.Files))
	for _, f := range b.Files {
		lines = append(lines, fingerprintLine(f.Path, update.NormalizeMode(f.Mode), f.SHA256))
	}
	return fingerprintOf(lines)
}

// KeepService remembers that this program has unregistered the background
// service and has to register it again, until that has worked. It is written
// first, so nothing that happens in between can lose the service.
func KeepService(dir string, on bool) error {
	p := filepath.Join(dir, "service-pending")
	if !on {
		return removeFile(p)
	}
	return atomicWriteFile(p, nil, 0600)
}

func ServicePending(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, "service-pending"))
	return err == nil
}

// UpdateHealth is how a new program tells the installer how far it has come.
type UpdateHealth struct {
	Nonce  string `json:"nonce"`
	PID    int    `json:"pid"`
	Shown  bool   `json:"shown,omitempty"`  // its window works, now it opens the state on disk
	OK     bool   `json:"ok,omitempty"`     // that works as well
	Failed string `json:"failed,omitempty"` // that does not
}

// HoldInstaller serializes installers even while the application owns agent.lock.
// To release it twice does nothing.
func HoldInstaller(dir string) (release func(), err error) {
	release, err = acquireFileLock(filepath.Join(dir, "update-installer.lock"))
	if errors.Is(err, errLockBusy) {
		return nil, ErrInstallerRuns
	}
	if err != nil {
		return nil, err
	}
	return sync.OnceFunc(release), nil
}

// ErrInstallerRuns passes by itself, unless that installer hangs.
var ErrInstallerRuns = errors.New("上次更新没有结束，请重启电脑")

// HoldTrial marks this process as the new program on trial for as long as it
// lives. It fails while another one does. Unlike a process number, a lock cannot
// be mistaken after a restart of the computer.
func HoldTrial(dir string) (release func(), err error) {
	return acquireFileLock(filepath.Join(dir, "update-trial.lock"))
}

func healthPath(dir string) string { return filepath.Join(dir, "update-health.json") }

func (h UpdateHealth) Save(dir string) error {
	b, err := json.Marshal(h)
	if err != nil {
		return err
	}
	return writeUpdateFile(healthPath(dir), b)
}

func ReadUpdateHealth(dir, nonce string) (UpdateHealth, bool) {
	var h UpdateHealth
	b, err := readUpdateFile(healthPath(dir))
	if err != nil || b == nil || json.Unmarshal(b, &h) != nil || h.Nonce != nonce || nonce == "" {
		return UpdateHealth{}, false
	}
	return h, true
}

func ClearUpdateHealth(dir string) error { return removeFile(healthPath(dir)) }

// UpdateNotes is what this computer remembers about updates between two starts.
type UpdateNotes struct {
	// Refused lists builds that did not work here. They are not tried again.
	Refused []int `json:"refused,omitempty"`
	// The build that the server wants, since when it has not been possible for a
	// reason that lies on this computer, and how often the installer gave up.
	Wanted int       `json:"wanted,omitempty"`
	Since  time.Time `json:"since,omitzero"`
	Fails  int       `json:"fails,omitempty"`
	// Last is the result that the server and the person still have to hear about.
	Last *UpdateOutcome `json:"last,omitempty"`
}

type UpdateOutcome struct {
	Result  string    `json:"result"` // updated, undone, failed
	From    int       `json:"from"`
	Build   int       `json:"build"`
	Version string    `json:"version"`
	Old     string    `json:"old"` // version before
	Reason  string    `json:"reason,omitempty"`
	Here    bool      `json:"here,omitempty"` // it failed for a reason on this computer
	At      time.Time `json:"at"`
	Told    bool      `json:"told,omitempty"`   // the person has seen it
	Posted  bool      `json:"posted,omitempty"` // the server knows it
}

func notesPath(dir string) string { return filepath.Join(dir, "update-notes.json") }

// ReadUpdateNotes is for display and other best-effort reads.
func ReadUpdateNotes(dir string) UpdateNotes {
	n, _ := LoadUpdateNotes(dir)
	return n
}

// LoadUpdateNotes distinguishes a first start from a temporarily inaccessible
// refusal list. Never overwrite the latter with an empty list.
func LoadUpdateNotes(dir string) (UpdateNotes, error) {
	var n UpdateNotes
	b, err := readUpdateFile(notesPath(dir))
	if err == nil && b != nil && json.Unmarshal(b, &n) != nil {
		return UpdateNotes{}, nil // as before, discard a corrupt file
	}
	return n, err
}

// MaxRefused is far more than there will ever be releases that somebody can still
// push. The lowest builds go first. The server keeps the same list.
const MaxRefused = 500

func (n UpdateNotes) Save(dir string) error {
	n.Refused = slices.Compact(slices.Sorted(slices.Values(n.Refused)))
	n.Refused = n.Refused[max(0, len(n.Refused)-MaxRefused):]
	b, err := json.Marshal(n)
	if err != nil {
		return err
	}
	return writeUpdateFile(notesPath(dir), b)
}

func (n UpdateNotes) Refuses(build int) bool { return slices.Contains(n.Refused, build) }

// SelfCheckArg makes a program say what it is, without looking at any data.
const SelfCheckArg = "--accts-self-check"

type selfCheck struct {
	Product string `json:"product"`
	Build   string `json:"build"`
}

// AnswerSelfCheck handles SelfCheckArg.
func AnswerSelfCheck(args []string) bool {
	if len(args) != 2 || args[1] != SelfCheckArg {
		return false
	}
	_ = json.NewEncoder(os.Stdout).Encode(selfCheck{update.Product, BuildVersion()})
	return true
}

// runsHere starts a new program only to see whether this computer can run it.
func runsHere(ctx context.Context, program string, build int) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := newHiddenCommand(ctx, program, SelfCheckArg).Output()
	var answer selfCheck
	if err != nil {
		return fmt.Errorf("新版本无法在这台电脑上运行: %w", err)
	}
	if json.Unmarshal(out, &answer) != nil || answer.Product != update.Product || answer.Build != strconv.Itoa(build) {
		return errors.New("新版本的程序身份不符")
	}
	return nil
}

var teamPattern = regexp.MustCompile(`(?m)^TeamIdentifier=([A-Z0-9]{10})$`)

// signingTeam returns the Apple team that signed an application, "" for none.
func signingTeam(ctx context.Context, app string) string {
	out, err := newHiddenCommand(ctx, "/usr/bin/codesign", "-dv", "--verbose=4", app).CombinedOutput()
	m := teamPattern.FindSubmatch(out)
	if err != nil || m == nil {
		return ""
	}
	return string(m[1])
}

// VerifyReplacement checks the staged program once more right before it is
// installed: every file against the signed release, and that it runs here.
func VerifyReplacement(ctx context.Context, app, stage, goos string, r *update.Release, b *update.BundleRelease) error {
	if err := verifyStaged(stage, goos, b); err != nil {
		return err
	}
	if goos != "darwin" {
		return runsHere(ctx, stage, r.Build)
	}
	if err := newHiddenCommand(ctx, "/usr/bin/codesign", "--verify", "--deep", "--strict", stage).Run(); err != nil {
		return errors.New("新版本的应用包不完整")
	}
	// Once there is an Apple signature, an application without it or with another
	// one can never follow.
	if team := signingTeam(ctx, app); team != "" {
		for path, id := range map[string]string{stage: BundleID, filepath.Join(stage, "Contents/Helpers/accts-agent"): BundleID + ".agent"} {
			rule := fmt.Sprintf(`=anchor apple generic and certificate leaf[subject.OU] = "%s" and identifier "%s"`, team, id)
			if newHiddenCommand(ctx, "/usr/bin/codesign", "--verify", "--deep", "--strict", "-R", rule, path).Run() != nil {
				return errors.New("应用或后台服务签名不匹配")
			}
		}
	}
	id, err := newHiddenCommand(ctx, "/usr/bin/plutil", "-extract", "CFBundleIdentifier", "raw", filepath.Join(stage, "Contents/Info.plist")).Output()
	if err != nil || strings.TrimSpace(string(id)) != BundleID {
		return errors.New("应用标识不匹配")
	}
	return errors.Join(runsHere(ctx, filepath.Join(stage, "Contents/MacOS/OliverACCTS"), r.Build), runsHere(ctx, filepath.Join(stage, "Contents/Helpers/accts-agent"), r.Build))
}

// verifyStaged compares the staged program with the signed list: nothing may be
// missing, different or in addition.
func verifyStaged(stage, goos string, b *update.BundleRelease) error {
	if goos == "windows" {
		return verifyFile(stage, b.Files[0], false)
	}
	want := make(map[string]update.FileArtifact, len(b.Files))
	for _, f := range b.Files {
		want[f.Path] = f
	}
	seen := 0
	err := filepath.WalkDir(stage, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(stage, p)
		f, ok := want[filepath.ToSlash(rel)]
		if !ok || !d.Type().IsRegular() {
			return fmt.Errorf("暂存目录出现意外文件: %s", rel)
		}
		seen++
		return verifyFile(p, f, true)
	})
	if err == nil && seen != len(b.Files) {
		err = errors.New("暂存目录文件不完整")
	}
	return err
}

func verifyFile(p string, f update.FileArtifact, mode bool) error {
	fi, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || mode && uint32(fi.Mode().Perm()) != update.NormalizeMode(f.Mode) {
		return fmt.Errorf("文件类型或权限不符: %s", f.Path)
	}
	if sum, size, err := update.HashFile(p); err != nil || size != f.Size || sum != f.SHA256 {
		return fmt.Errorf("文件校验失败: %s", f.Path)
	}
	return nil
}

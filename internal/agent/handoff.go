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
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/update"
)

// Phases of an update, in this order. The record is written before each step, so
// whoever finds it after a crash knows what may have happened.
const (
	UpdatePrepared = "prepared" // the Core has stopped changing things
	UpdateReady    = "ready"    // all old processes were told to end, the installer may start
	UpdateSwapping = "swapping" // old and new are being exchanged
	UpdateStarted  = "started"  // the new program has to show that it works
	UpdateTrial    = "trial"    // it does. The old one is kept until it has worked for a while
	UpdateUndone   = "undone"   // the old program is back
)

// UpdateRecord contains no account material. Stage holds the new program before
// the exchange and the old one after it. It lies next to the application, so that
// both can be exchanged at once.
type UpdateRecord struct {
	HostPID        int    `json:"hostPid"`
	HelperPID      int    `json:"helperPid"` // the process that holds the state lock, HostPID if it is the same
	InstallerPID   int    `json:"installerPid,omitempty"`
	App            string `json:"app"`
	Stage          string `json:"stage"`
	FromBuild      int    `json:"fromBuild"`
	FromVersion    string `json:"fromVersion"`
	Build          int    `json:"build"`
	Version        string `json:"version"`
	Nonce          string `json:"nonce"`
	Phase          string `json:"phase"`
	Reason         string `json:"reason,omitempty"` // why it was undone
	RestoreService bool   `json:"restoreService,omitempty"`
	Reopen         bool   `json:"reopen,omitempty"`   // a window was open
	Original       string `json:"original,omitempty"` // identifies the old program on disk
	Starts         int    `json:"starts,omitempty"`   // of the new program that did not end in order
	// At is when the update began. Process numbers mean nothing long after that,
	// other programs get them.
	At time.Time `json:"at"`
}

var updatePhases = []string{UpdatePrepared, UpdateReady, UpdateSwapping, UpdateStarted, UpdateTrial, UpdateUndone}

func (r UpdateRecord) valid() bool {
	return r.HelperPID > 0 && r.HostPID > 0 && filepath.IsAbs(r.App) && r.Build > r.FromBuild && r.FromBuild > 0 && r.Nonce != "" &&
		r.Stage == StagePath(r.App, r.Build) && slices.Contains(updatePhases, r.Phase)
}

func (r UpdateRecord) Save(dir string) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(dir, "update-handoff.json"), b, 0600)
}
func ClearUpdateRecord(dir string) error {
	return removeFile(filepath.Join(dir, "update-handoff.json"))
}
func ReadUpdateRecord(dir string) (*UpdateRecord, error) {
	b, err := readOptionalFile(filepath.Join(dir, "update-handoff.json"))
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
func checkUpdateJournal(dir string) error {
	r, err := ReadUpdateRecord(dir)
	if err != nil || r != nil && r.Phase != UpdateTrial && r.Phase != UpdateUndone {
		return errors.New("更新交接未完成，请打开 Oliver ACCTS 修复")
	}
	return nil
}

// StagePath is where the program of a build waits next to the installed one.
func StagePath(app string, build int) string {
	dir, name := filepath.Split(app)
	ext := filepath.Ext(name)
	return filepath.Join(dir, "."+strings.TrimSuffix(name, ext)+".update-"+strconv.Itoa(build)+ext)
}

// UpdateHealth is how a new program tells the installer how far it has come.
type UpdateHealth struct {
	Nonce string `json:"nonce"`
	PID   int    `json:"pid"`
	OK    bool   `json:"ok"`
}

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
	return atomicWriteFile(healthPath(dir), b, 0600)
}

func ReadUpdateHealth(dir, nonce string) (UpdateHealth, bool) {
	var h UpdateHealth
	b, err := readOptionalFile(healthPath(dir))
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
	// The build that the server wants, and since when this computer has known
	// and been able to get it.
	Wanted int       `json:"wanted,omitempty"`
	Since  time.Time `json:"since,omitzero"`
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
	At      time.Time `json:"at"`
	Told    bool      `json:"told,omitempty"`   // the person has seen it
	Posted  bool      `json:"posted,omitempty"` // the server knows it
}

func notesPath(dir string) string { return filepath.Join(dir, "update-notes.json") }

// ReadUpdateNotes never fails: without the notes an update is just tried again.
func ReadUpdateNotes(dir string) UpdateNotes {
	var n UpdateNotes
	if b, err := readOptionalFile(notesPath(dir)); err == nil && b != nil && json.Unmarshal(b, &n) != nil {
		return UpdateNotes{}
	}
	return n
}

func (n UpdateNotes) Save(dir string) error {
	n.Refused = n.Refused[max(0, len(n.Refused)-20):]
	b, err := json.Marshal(n)
	if err != nil {
		return err
	}
	return atomicWriteFile(notesPath(dir), b, 0600)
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

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The journal contains no account material. Staging lives next to the app so
// the independent installer can exchange both directories atomically.
type UpdateRecord struct {
	HostPID, HelperPID int
	OriginalInode      uint64
	App, Stage         string
	RestoreService     bool
	Phase              string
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
	if json.Unmarshal(b, &r) != nil || r.HelperPID <= 0 || r.HostPID <= 0 || !filepath.IsAbs(r.App) || r.Stage != stagePath(r.App, r.HelperPID) || !slices.Contains([]string{"prepared", "ready", "swapping", "committed"}, r.Phase) {
		return nil, errors.New("更新记录无效，请检查安装")
	}
	return &r, nil
}

// Writers must check the journal under agent.lock before any local recovery.
func checkUpdateJournal(dir string) error {
	if r, err := ReadUpdateRecord(dir); err != nil || r != nil {
		return errors.New("更新交接未完成，请打开 Oliver ACCTS 修复")
	}
	return nil
}

func stagePath(app string, pid int) string {
	return filepath.Join(filepath.Dir(app), "."+filepath.Base(app)+".staging-"+strconv.Itoa(pid)+".app")
}

var teamPattern = regexp.MustCompile(`(?m)^TeamIdentifier=([A-Z0-9]{10})$`)

func signingTeam(ctx context.Context, app string) (string, error) {
	out, err := newHiddenCommand(ctx, "/usr/bin/codesign", "-dv", "--verbose=4", app).CombinedOutput()
	m := teamPattern.FindSubmatch(out)
	if err != nil || m == nil {
		return "", errors.New("当前安装未使用开发者签名，请手动更新")
	}
	return string(m[1]), nil
}

// VerifyReplacement authenticates the old and new code against the installed
// developer identity before executing anything in the downloaded bundle.
func VerifyReplacement(ctx context.Context, app, stage, dir string) error {
	team, err := signingTeam(ctx, app)
	if err != nil {
		return err
	}
	for _, bundle := range []string{app, stage} {
		for _, item := range []struct{ path, id string }{{bundle, "com.oliver.accts"}, {filepath.Join(bundle, "Contents/Helpers/accts-agent"), "com.oliver.accts.agent"}} {
			rule := fmt.Sprintf(`=anchor apple generic and certificate leaf[subject.OU] = "%s" and identifier "%s"`, team, item.id)
			path, err := filepath.EvalSymlinks(item.path)
			if err != nil || path != item.path || newHiddenCommand(ctx, "/usr/bin/codesign", "--verify", "--deep", "--strict", "-R", rule, item.path).Run() != nil {
				return errors.New("应用或后台服务签名不匹配")
			}
		}
		id, err := newHiddenCommand(ctx, "/usr/bin/plutil", "-extract", "CFBundleIdentifier", "raw", filepath.Join(bundle, "Contents/Info.plist")).Output()
		if err != nil || strings.TrimSpace(string(id)) != "com.oliver.accts" {
			return errors.New("应用标识不匹配")
		}
	}
	helper := filepath.Join(stage, "Contents/Helpers/accts-agent")
	out, err := newHiddenCommand(ctx, helper, "check-compat", "-state-dir", dir, "-protocol", "2", "-schema", strconv.Itoa(SnapshotSchemaVersion)).Output()
	var h Hello
	if err != nil || json.Unmarshal(out, &h) != nil || !h.Compatible || h.ProtocolVersion != 2 || h.SchemaVersion != SnapshotSchemaVersion || h.Build == "" || h.HostMode != "check" {
		return errors.New("更新版本与本机状态不兼容")
	}
	for _, method := range CoreMethods {
		if !slices.Contains(h.SupportedMethods, method) {
			return errors.New("更新版本缺少必要操作")
		}
	}
	return nil
}

package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/vault"
)

const demoNote = "测试客户甲 <b>微信</b>"

func (f *poolFixture) note(card, text string) {
	f.t.Helper()
	exclusiveOK(f.t, f.st.EditExclusive(card, ExclusiveEdit{Note: &text}, "platform"))
}

// noteOf is what the administrator sees.
func (f *poolFixture) noteOf(card string) string {
	f.t.Helper()
	snap, err := f.st.BuildSnapshot("platform", "", nil)
	exclusiveOK(f.t, err)
	for _, a := range snap.ExclusiveAccounts {
		if a.ID == card {
			return a.Note
		}
	}
	f.t.Fatal("no such card")
	return ""
}

// dump reads the whole database, one line per row, without the notes themselves.
func (f *poolFixture) dump(skip ...string) (out []string) {
	f.t.Helper()
	for table, cols := range schemaColumns(f.t, f.st.db) {
		if slices.Contains(skip, table) {
			continue
		}
		var parts []string
		for _, c := range cols {
			if name, _, _ := strings.Cut(c, " "); table != "exclusive_accounts" || name != "note" {
				parts = append(parts, `quote("`+name+`")`)
			}
		}
		rows, err := f.st.db.Query(fmt.Sprintf(`SELECT %s FROM "%s"`, strings.Join(parts, `||','||`), table))
		exclusiveOK(f.t, err)
		for rows.Next() {
			var row string
			exclusiveOK(f.t, rows.Scan(&row))
			out = append(out, table+": "+row)
		}
		exclusiveOK(f.t, errors.Join(rows.Err(), rows.Close()))
	}
	slices.Sort(out)
	return out
}

func TestNoteWithANewCard(t *testing.T) {
	f := newPoolFixture(t)
	add := func(mail, note string) (string, error) {
		return f.st.CreateExclusive(ExclusiveInput{Email: mail, Password: "pw", TOTPSecret: demoExclusiveSeed, Plan: "plus", Note: note}, "platform")
	}
	for in, want := range map[string]string{
		"": "", " \r\n\t ": "", "  甲\r\n乙\n丙\t丁 戊  ": "甲 乙 丙 丁 戊", demoNote: demoNote,
		strings.Repeat("👍", 64): strings.Repeat("👍", 64), "\n" + strings.Repeat("字", 64) + " ": strings.Repeat("字", 64),
	} {
		f.seq++
		id, err := add(fmt.Sprintf("n%d@example.test", f.seq), in)
		exclusiveOK(t, err)
		if got := f.noteOf(id); got != want {
			t.Errorf("%q became %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("字", 65)
	id, err := add("long@example.test", long)
	if !errors.Is(err, ErrInvalid) || id != "" || strings.Contains(err.Error(), "字字") {
		t.Fatal(id, err)
	}
	for _, row := range f.dump() {
		if strings.Contains(row, "测试客户甲") || strings.Contains(row, "字字") {
			t.Fatal("a note outside its column: " + row)
		}
	}
}

func TestNoteChangesNothingElse(t *testing.T) {
	f := newShop(t)
	f.signsIn(ClientLoginOn)
	u := f.user("alice", "")
	d, other := f.laptop(u), f.laptop(u)
	id := f.unseen("one", "plus")
	f.fund(u, 5000, 0)
	f.buy(u, f.plus(1000), "")
	f.signIn(u, d, id, "a")
	begun := f.begin(u, other, id)

	same := func(when string, note string) {
		t.Helper()
		before, card := f.dump("audit_logs"), loadExclusiveTest(t, f.st, id)
		f.now = f.now.Add(time.Minute)
		f.note(id, note)
		if after := f.dump("audit_logs"); !slices.Equal(before, after) {
			t.Fatalf("%s: the note changed more than itself", when)
		}
		if a := loadExclusiveTest(t, f.st, id); a.Status != card.Status || a.Fault != card.Fault || a.LoginNote != card.LoginNote || a.faultCount != card.faultCount {
			t.Fatalf("%s: %+v", when, a)
		}
		if got := f.noteOf(id); got != note {
			t.Fatalf("%s: %q", when, got)
		}
	}
	same("in use", demoNote)
	f.audited(id, "exclusive.edit", "已修改备注")
	f.note(id, "  "+demoNote+"\n") // nothing new
	f.audited(id, "exclusive.edit", "已修改备注")
	if _, err := f.st.SigninBegan(other, id, begun); err != nil {
		t.Fatal("the sign-in was ended", err)
	}
	same("emptied", "")
	same("again", demoNote)

	// A refused card stays refused, and its order stays stopped.
	exclusiveOK(t, f.st.LoseDeviceLogin(u, d, id, 1))
	if _, err := f.refuse(u, d, id, "blocked"); err != nil {
		t.Fatal(err)
	}
	if loadExclusiveTest(t, f.st, id).Fault == "" {
		t.Fatal("not refused")
	}
	same("refused", "被停用")

	// With something else it is saved as before, and saving nothing keeps it.
	text := "改过"
	exclusiveOK(t, f.st.EditExclusive(id, ExclusiveEdit{Password: "another", Note: &text}, "platform"))
	f.audited(id, "exclusive.edit", "已修改密码、备注")
	exclusiveOK(t, f.st.EditExclusive(id, ExclusiveEdit{}, "platform"))
	if a := loadExclusiveTest(t, f.st, id); a.Fault != "" || f.noteOf(id) != text {
		t.Fatalf("%+v", a)
	}
	// What is refused changes no note, and what is the same does not hold one up.
	wrong := "不该保存"
	if err := f.st.EditExclusive(id, ExclusiveEdit{TOTPSecret: "123", Note: &wrong}, "platform"); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	long := strings.Repeat("字", 65)
	if err := f.st.EditExclusive(id, ExclusiveEdit{Note: &long}, "platform"); !errors.Is(err, ErrInvalid) || strings.Contains(err.Error(), "字字") {
		t.Fatal(err)
	}
	if got := f.noteOf(id); got != text {
		t.Fatal(got)
	}
	last := "最后"
	exclusiveOK(t, f.st.EditExclusive(id, ExclusiveEdit{Plan: "plus", Note: &last}, "platform"))
	if got := f.noteOf(id); got != last {
		t.Fatal(got)
	}

	// The service is over: nothing else can be changed, and it is not put in stock.
	id = f.unseen("two", "plus")
	exclusiveOK(t, f.st.AssignExclusive(id, u, "platform"))
	f.now = f.now.Add(60 * day)
	wantCode(t, f.st.EditExclusive(id, ExclusiveEdit{Password: "late"}, "platform"), "card_over")
	same("over", "旧客户")
	if a := loadExclusiveTest(t, f.st, id); a.TenantID != u {
		t.Fatal("taken from its owner")
	}
	if err := f.st.EditExclusive("exc_none", ExclusiveEdit{Note: &last}, "platform"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestNoteIsOnlyForTheAdministrator(t *testing.T) {
	f := newPoolFixture(t)
	f.signsIn(ClientLoginOn)
	u := exclusiveUser(t, f.st, "alice")
	d := f.laptop(u)
	id := f.unseen("one", "plus")
	exclusiveOK(t, f.st.AssignExclusive(id, u, "platform"))
	f.signIn(u, d, id, "a")
	f.note(id, demoNote)
	mine, err := f.st.BuildSnapshot("tenant", u, nil)
	exclusiveOK(t, err)
	state, err := f.st.ExclusiveState(u, d)
	exclusiveOK(t, err)
	if len(mine.ExclusiveAccounts) != 1 || len(state.ExclusiveAccounts) != 1 {
		t.Fatal("no card to look at")
	}
	for name, v := range map[string]any{"portal": mine, "computer": state, "card": loadExclusiveTest(t, f.st, id)} {
		raw, err := json.Marshal(v)
		exclusiveOK(t, err)
		if strings.Contains(string(raw), "测试客户甲") || strings.Contains(string(raw), `"note"`) {
			t.Errorf("%s has the note", name)
		}
	}
	deleteForTest(t, f.st, id)
	for _, row := range f.dump() {
		if strings.Contains(row, "测试客户甲") {
			t.Error("left after the deletion: " + row)
		}
	}
	var left int
	exclusiveOK(t, f.st.db.QueryRow(`SELECT count(*) FROM exclusive_accounts WHERE note<>''`).Scan(&left))
	if left != 0 {
		t.Fatal(left)
	}
}

// The servers before the note have no such column. They can open what this one
// has written, and what they write leaves the note alone.
func TestNoteColumnIsAdded(t *testing.T) {
	v, err := vault.New(make([]byte, 32))
	exclusiveOK(t, err)
	path := filepath.Join(t.TempDir(), "accts.db")
	open := func() *poolFixture {
		s, err := Open(path, v)
		exclusiveOK(t, err)
		return &poolFixture{t: t, st: s, now: time.Now()}
	}
	f := open()
	id := f.unseen("one", "plus")
	want := schemaColumns(t, f.st.db)["exclusive_accounts"]
	_, err = f.st.db.Exec(`ALTER TABLE exclusive_accounts DROP COLUMN note`)
	exclusiveOK(t, err)
	exclusiveOK(t, f.st.Close())

	f = open()
	if got := schemaColumns(t, f.st.db)["exclusive_accounts"]; !slices.Equal(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if f.noteOf(id) != "" {
		t.Fatal("a note from nowhere")
	}
	f.note(id, demoNote)
	// As the server before does it.
	for _, q := range []string{
		`UPDATE exclusive_accounts SET plan_type='pro',service_days=20,fault='',fault_at=0,fault_count=0,login_note='' WHERE id='` + id + `'`,
		`INSERT INTO exclusive_accounts(id,email,enc_profile,has_inbox,plan_type,created_at,ends_at,service_days) VALUES('exc_old','old@example.test',x'00',0,'plus',1,99,28)`,
	} {
		_, err = f.st.db.Exec(q)
		exclusiveOK(t, err)
	}
	exclusiveOK(t, f.st.Close())
	f = open()
	defer f.st.Close()
	if a, b := f.noteOf(id), f.noteOf("exc_old"); a != demoNote || b != "" {
		t.Fatal(a, b)
	}
}

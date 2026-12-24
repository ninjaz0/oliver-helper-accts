package store

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

// web/tests/paste-line.test.mjs reads the same examples.
func TestPastedLines(t *testing.T) {
	raw, err := os.ReadFile("testdata/paste-lines.json")
	if err != nil {
		t.Fatal(err)
	}
	var examples []struct{ Name, Line, Email, Password, Seed, Link string }
	if err = json.Unmarshal(raw, &examples); err != nil || len(examples) < 20 {
		t.Fatal(len(examples), err)
	}
	for _, c := range examples {
		in := ExclusiveInput{Line: c.Line}
		err := in.validate()
		if c.Email == "" {
			if err == nil {
				t.Errorf("%s: took %q as the password", c.Name, in.Password)
			}
			continue
		}
		if err != nil || in.Email != c.Email || in.Password != c.Password || in.TOTPSecret != strings.ToUpper(c.Seed) || in.InboxURL != c.Link {
			t.Errorf("%s: %v %q %q %q %q", c.Name, err, in.Email, in.Password, in.TOTPSecret, in.InboxURL)
		}
	}
}

func TestALinkBelongsToTheAccount(t *testing.T) {
	key := "qm_" + strings.Repeat("0a", 32)
	link := "https://mail.example.test/quick/#/open/" + key + "/one%40example.test"
	s := openTestStore(t)
	add := func(email string) (string, error) {
		return s.CreateExclusive(ExclusiveInput{Email: email, Password: "pass", TOTPSecret: demoExclusiveSeed, InboxURL: link}, "platform")
	}
	if _, err := add("two@example.test"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "另一个邮箱") || strings.Contains(err.Error(), key) {
		t.Fatal(err)
	}
	if _, err := add("One@example.test"); err != nil {
		t.Fatal(err)
	}
	id, err := s.CreateExclusive(ExclusiveInput{Email: "two@example.test", Password: "pass", TOTPSecret: demoExclusiveSeed}, "platform")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.EditExclusive(id, ExclusiveEdit{InboxURL: &link}, "platform"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "另一个邮箱") || strings.Contains(err.Error(), key) {
		t.Fatal(err)
	}
}

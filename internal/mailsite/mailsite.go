// Package mailsite looks for the code that OpenAI has sent by email on a website
// that has the mail of an account. The website may want to know that a person is
// there. That is up to the person in front of the window: this package only says
// where the check is, so that nothing else of the page has to show.
package mailsite

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/signin"
)

//go:embed page.js
var pageScript string

// Page is what page.js reports.
type Page struct {
	URL     string  `json:"url"`
	State   string  `json:"state"`
	Born    float64 `json:"born"`
	Visible string  `json:"visible"`
	Check   *Check  `json:"check"`
}

// Check is a check for people.
type Check struct {
	Kind   string      `json:"kind"`
	Passed bool        `json:"passed"`
	Puzzle bool        `json:"puzzle"` // it wants more than a click
	Hole   signin.Rect `json:"hole"`   // empty while it takes no room
	Whole  bool        `json:"whole"`  // all of it is in the part of the page that shows
}

func do(ctx context.Context, w signin.Window, cmd map[string]any, out any) error {
	raw, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	text, _, err := w.Eval(ctx, strings.TrimRight(strings.TrimSpace(pageScript), ";")+"("+string(raw)+")")
	if err != nil {
		return err
	}
	if text == "" {
		return errors.New("no answer from the page")
	}
	return json.Unmarshal([]byte(text), out)
}

// Look describes the page that is showing.
func Look(ctx context.Context, w signin.Window) (p Page, err error) {
	return p, do(ctx, w, map[string]any{"do": "look"}, &p)
}

// Centre scrolls to the check.
func Centre(ctx context.Context, w signin.Window) error {
	var done struct{ OK bool }
	return do(ctx, w, map[string]any{"do": "centre"}, &done)
}

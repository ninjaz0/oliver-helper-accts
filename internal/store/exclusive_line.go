package store

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/ninjaz0/oliver-helper-accts/internal/inbox"
)

var (
	lineEmail = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s.]+$`)
	lineLink  = regexp.MustCompile(`---https?://`)
)

// splitLine takes a pasted line apart: email, password, seed and maybe a link.
// Some sellers put four dashes in between, others three. With another part than
// these it gives up instead of guessing. web/admin/paste-line.js does the same,
// and testdata/paste-lines.json has the examples for both.
func splitLine(line string) (parts [4]string, ok bool) {
	if strings.ContainsAny(line, "\r\n") {
		return parts, false
	}
	if strings.Contains(line, "----") {
		pieces := strings.Split(line, "----")
		if len(pieces) != 3 && len(pieces) != 4 {
			return parts, false
		}
		copy(parts[:], pieces)
		return parts, true
	}
	email, rest, _ := strings.Cut(line, "---")
	link := ""
	switch at := lineLink.FindAllStringIndex(rest, -1); len(at) {
	case 0:
	case 1:
		rest, link = rest[:at[0][0]], rest[at[0][0]+3:]
	default:
		return parts, false
	}
	pieces := strings.Split(rest, "---")
	if len(pieces) != 2 || !lineEmail.MatchString(strings.TrimSpace(email)) {
		return parts, false
	}
	if _, err := cleanSeed(pieces[1]); err != nil {
		return parts, false
	}
	return [4]string{email, pieces[0], pieces[1], link}, true
}

// checkInboxOwner refuses the link of another account's mailbox.
func checkInboxOwner(link, email string) error {
	if err := inbox.CheckOwner(link, email); err != nil {
		return fmt.Errorf("%w: %s", ErrInvalid, err)
	}
	return nil
}

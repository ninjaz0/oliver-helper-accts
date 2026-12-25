package appinstall

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Taking back an installation follows one rule: only what can be proven to be
// ours is removed, everything else stays. OpenAI's own installer uses the same
// names, targets and contents, so those prove nothing. What does:
//   - a release has our random mark in it, and got it before it got its name;
//   - a link or a small file is the very object that the journal has noted before
//     it got its name (see fileNumber);
//   - everything that has not got its name yet carries the mark in its own.
//
// If only one of the names belongs to something else, somebody has installed Codex
// in another way since. That may use what is ours, so all of it stays. The
// leftovers that have been put aside go in that case, as OpenAI's installer would
// have replaced them, but for the folder of a release whose place is still free.

// link is one of ours.
type link struct{ Path, Target string }

// journal says what an installation is about to change, before it does. Whoever
// finds it later takes everything back.
type journal struct {
	Mark     string // of this installation, random
	Done     bool   // it worked, only the tidying is left
	Staging  string
	Release  string
	Links    []link
	Marker   string            // says that updates follow the newest version
	History  string            // which release was chosen, empty on Windows
	Previous string            // the release that was chosen before
	Aside    []string          // what an earlier Codex has left behind under a name that is needed
	Made     map[string]string // the identities of links and files
	Dirs     []string          // new folders
	Path     *pathEdit
	Others   bool // somebody has installed Codex in another way since, so ours stays
}

const (
	markFile = ".accts-install"
	lockWait = 2 * time.Minute
	patience = 10 * time.Second // for new files
	brief    = 2 * time.Second  // for old ones, with somebody waiting
)

var (
	errBusy       = errors.New("another installation of Codex is running")
	errUnfinished = errors.New("the last installation cannot be taken back yet")
)

func newMark() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b) // never fails
	return hex.EncodeToString(b)
}

// spare is where a link or a file is made before it moves to p, and saved where
// that goes which was at p before.
func (j *journal) spare(p string) string { return p + ".accts-" + j.Mark }
func (j *journal) saved(p string) string { return p + ".accts-old-" + j.Mark }

// names are those of the links and the small files.
func (j *journal) names() []string {
	names := append(linkPaths(j.Links), j.Marker)
	if j.History != "" {
		names = append(names, j.History)
	}
	return names
}

// note remembers what is at a path now and will be at p.
func (j *journal) note(p, now string) error {
	id, err := fileNumber(now)
	if err != nil {
		return err
	}
	if j.Made == nil {
		j.Made = map[string]string{}
	}
	j.Made[p] = id
	return nil
}

func (j *journal) spareFile(p, text string) error {
	if err := writeSynced(j.spare(p), []byte(text), 0644); err != nil {
		return err
	}
	return j.note(p, j.spare(p))
}

// spares makes the links and the marker, and notes what they are before anything
// gets a name that somebody else could use as well.
func (c *codexPlacer) spares(j *journal) error {
	for _, l := range j.Links {
		if err := os.MkdirAll(filepath.Dir(l.Path), 0755); err != nil {
			return err
		}
		if err := c.link(l.Target, j.spare(l.Path)); err != nil {
			return err
		}
		if err := j.note(l.Path, j.spare(l.Path)); err != nil {
			return err
		}
	}
	return errors.Join(j.spareFile(j.Marker, filepath.Base(j.Release)), c.write(j))
}

func (c *codexPlacer) name(j *journal) {
	name := c.version + "-" + c.files.target
	releases, current := filepath.Join(c.root(), "releases"), filepath.Join(c.root(), "current")
	j.Release = filepath.Join(releases, name)
	j.Staging = filepath.Join(releases, ".staging."+name+".accts-"+j.Mark)
	j.Links = append([]link{{current, j.Release}}, codexLinks(c.bin, current)...)
	j.Marker = filepath.Join(c.root(), "auto-update-version")
	if keepsHistory {
		j.History = filepath.Join(c.root(), "selection-history")
	}
}

// prepare finds out what is in the way. When somebody removes Codex by hand, much
// of it usually stays. What clearly comes from OpenAI's installer is put aside, and
// comes back if the installation fails. Anything else is left alone.
func (c *codexPlacer) prepare(j *journal) error {
	c.name(j)
	releases, current := filepath.Dir(j.Release), j.Links[0].Path
	folder := func(p string, st os.FileInfo) bool { return st.IsDir() }
	file := func(p string, st os.FileInfo) bool { return st.Mode().IsRegular() }
	type place struct {
		path string
		left func(string, os.FileInfo) bool // whether it is a leftover
	}
	places := []place{{j.Release, folder}, {j.Marker, file}, {current, func(p string, _ os.FileInfo) bool {
		to, err := os.Readlink(p)
		return err == nil && sameTarget(filepath.Dir(plainTarget(to)), releases)
	}}}
	for _, l := range j.Links[1:] {
		places = append(places, place{l.Path, func(p string, _ os.FileInfo) bool {
			return leadsTo(p, l.Target) || slices.ContainsFunc(oldTargets(current), func(old string) bool { return leadsTo(p, old) })
		}})
	}
	if j.History != "" {
		places = append(places, place{j.History, file})
	}
	for _, p := range places {
		st, err := os.Lstat(p.path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !p.left(p.path, st) {
			return errInWay{p.path}
		}
		j.Aside = append(j.Aside, p.path)
	}
	if to, err := os.Readlink(current); err == nil && exists(current) {
		if old := filepath.Base(plainTarget(to)); old != filepath.Base(j.Release) {
			j.Previous = old
		}
	}
	return nil
}

// occupied also says so for a link that leads nowhere.
func occupied(p string) bool { _, err := os.Lstat(p); return err == nil }

func leadsTo(p, target string) bool {
	to, err := os.Readlink(p)
	return err == nil && sameTarget(plainTarget(to), target)
}

func move(patience time.Duration, from, to string) error {
	return patiently(patience, func() error { return renameFolder(from, to) })
}

func writeSynced(p string, text []byte, mode os.FileMode) error {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(text)
	return errors.Join(err, f.Sync(), f.Close())
}

// write replaces the journal as a whole. It is on the disk before anything that it
// announces, or a power cut could leave changes that nobody knows of.
func (c *codexPlacer) write(j *journal) error {
	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}
	next := c.journal() + ".new"
	if err := writeSynced(next, raw, 0600); err != nil {
		_ = os.Remove(next)
		return err
	}
	if err := os.Rename(next, c.journal()); err != nil {
		return err
	}
	syncFolder(c.dir)
	return nil
}

func (c *codexPlacer) lockFile() string { return filepath.Join(c.root(), "install.lock") }

// lock keeps OpenAI's installer out, which uses the same file. On a Mac without
// lockf it uses another way, so nothing here relies on being alone.
func (c *codexPlacer) lock(ctx context.Context, wait time.Duration) (unlock func(), isNew bool, err error) {
	for end := time.Now().Add(wait); ; {
		f, isNew, err := tryLock(c.lockFile())
		if err == nil {
			open := true
			return func() {
				if open {
					open = false
					f.Close()
				}
			}, isNew, nil
		}
		if !errors.Is(err, errBusy) || time.Now().After(end) {
			return nil, false, err
		}
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// sweep takes back what an interrupted installation has done.
func (c *codexPlacer) sweep() { _ = c.tidy(context.Background(), 0) }

// tidy does so too, and says if something is left.
func (c *codexPlacer) tidy(ctx context.Context, wait time.Duration) error {
	raw, err := os.ReadFile(c.journal())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var j journal
	switch {
	case json.Unmarshal(raw, &j) != nil || j.Mark == "":
		return os.Remove(c.journal()) // not one of ours
	case j.Done:
		c.finish(&j)
	default:
		unlock := func() {}
		if exists(c.root()) {
			free, isNew, err := c.lock(ctx, wait)
			if err != nil {
				return err
			}
			if unlock = free; isNew {
				_ = j.note(c.lockFile(), c.lockFile())
			}
		}
		c.undo(&j, unlock, brief)
		unlock()
	}
	if occupied(c.journal()) {
		return errUnfinished
	}
	return nil
}

// finish leaves nothing but what OpenAI's installer would. If something of it is
// still in use, the next start tries again.
func (c *codexPlacer) finish(j *journal) {
	var failed error
	if j.marked(j.Release) {
		failed = os.Remove(filepath.Join(j.Release, markFile))
	}
	for _, p := range j.Aside {
		failed = errors.Join(failed, os.RemoveAll(j.saved(p)))
	}
	if failed == nil {
		_ = os.Remove(c.journal())
	}
}

func (j *journal) marked(release string) bool {
	raw, err := os.ReadFile(filepath.Join(release, markFile))
	return err == nil && string(raw) == j.Mark
}

// untouched says that what was at p before has not been put aside, or is back.
func (j *journal) untouched(p string) bool {
	return slices.Contains(j.Aside, p) && !occupied(j.saved(p))
}

func (j *journal) made(p string) bool {
	id, err := fileNumber(p)
	return err == nil && id == j.Made[p]
}

// undo leaves everything as it was, see the rule above. The journal goes last, so
// that the next start tries again if something could not be removed.
func (c *codexPlacer) undo(j *journal, unlock func(), patience time.Duration) {
	var failed error
	keep := func(err error) {
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			failed = errors.Join(failed, err)
		}
	}
	remove := func(p string) { keep(patiently(patience, func() error { return os.RemoveAll(p) })) }
	names, marked := j.names(), j.marked(j.Release)
	others := j.Others || occupied(j.Release) && !marked && !j.untouched(j.Release)
	for _, p := range names {
		others = others || occupied(p) && !j.made(p) && !j.untouched(p)
	}
	if others && !j.Others {
		// Further down the proof for this goes, and somebody may have to try again.
		j.Others = true
		if err := c.write(j); err != nil {
			unlock()
			return
		}
	}
	switch {
	case !others:
		if j.Path != nil {
			keep(j.Path.undo())
		}
		slices.Reverse(names)
		for _, p := range names {
			if j.made(p) {
				keep(patiently(patience, func() error { return os.Remove(p) }))
			}
		}
		if marked { // Half of it would no longer have the mark, but this name does.
			keep(move(patience, j.Release, j.Staging))
		}
	case marked:
		keep(os.Remove(filepath.Join(j.Release, markFile)))
	}
	remove(j.Staging)
	for _, p := range names {
		remove(j.spare(p))
	}
	for _, p := range j.Aside {
		switch {
		case !occupied(j.saved(p)):
		case !occupied(p) && (p == j.Release || !others):
			keep(move(patience, j.saved(p), p))
		case others:
			remove(j.saved(p))
		}
	}
	unlock() // Windows does not remove it before that.
	if j.made(c.lockFile()) {
		_ = os.Remove(c.lockFile()) // If the other installer has it now, it is welcome to it.
	}
	for i := len(j.Dirs) - 1; i >= 0; i-- {
		_ = os.Remove(j.Dirs[i]) // only if it is empty
	}
	if failed == nil {
		_ = os.Remove(c.journal())
	}
}

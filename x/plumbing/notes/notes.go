// Package notes reads and writes git notes: content attached to an object
// without changing the object itself.
//
// Notes live on a notes ref, such as refs/notes/commits. The ref points at a
// commit whose tree maps the hex hash of each annotated object to a blob
// holding its note. Git may split those names into fan-out directories
// ("ab/cdef…") once a tree grows large; reading handles both layouts, and
// writing produces a flat tree, which git reads just the same.
//
// The concepts follow git-notes(1): https://git-scm.com/docs/git-notes
package notes

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage"
)

// DefaultRef is the notes ref git uses when none is configured.
const DefaultRef plumbing.ReferenceName = "refs/notes/commits"

// ErrNotFound is returned when an object has no note on the notes ref.
var ErrNotFound = errors.New("note not found")

// Notes reads and writes the notes on one notes ref.
type Notes struct {
	storer storage.Storer
	ref    plumbing.ReferenceName
}

// New returns the notes stored on ref in the repository behind storer.
func New(storer storage.Storer, ref plumbing.ReferenceName) *Notes {
	return &Notes{storer: storer, ref: ref}
}

// Get returns the note attached to target.
func (n *Notes) Get(target plumbing.Hash) ([]byte, error) {
	t, err := n.load()
	if err != nil {
		return nil, err
	}

	h, ok := t.notes[target.String()]
	if !ok {
		return nil, ErrNotFound
	}

	blob, err := object.GetBlob(n.storer, h)
	if err != nil {
		return nil, err
	}
	r, err := blob.Reader()
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()

	return io.ReadAll(r)
}

// Set attaches content to target, replacing any note it already has, and
// records the change as a new commit on the notes ref signed by sig.
func (n *Notes) Set(target plumbing.Hash, content []byte, sig object.Signature) error {
	t, err := n.load()
	if err != nil {
		return err
	}

	blob := n.storer.NewEncodedObject()
	blob.SetType(plumbing.BlobObject)
	blob.SetSize(int64(len(content)))
	w, err := blob.Writer()
	if err != nil {
		return err
	}
	if _, err := w.Write(content); err != nil {
		_ = w.Close()
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	h, err := n.storer.SetEncodedObject(blob)
	if err != nil {
		return err
	}

	t.notes[target.String()] = h

	return n.commit(t, sig, "Notes added by go-git\n")
}

// Remove deletes the note attached to target, recording the change as a new
// commit on the notes ref signed by sig.
func (n *Notes) Remove(target plumbing.Hash, sig object.Signature) error {
	t, err := n.load()
	if err != nil {
		return err
	}

	if _, ok := t.notes[target.String()]; !ok {
		return ErrNotFound
	}
	delete(t.notes, target.String())

	return n.commit(t, sig, "Notes removed by go-git\n")
}

// notesTree is the content of a notes ref: the note blob of each annotated
// object, keyed by the object's hex hash, plus any other files git keeps in
// the tree, keyed by their path.
type notesTree struct {
	tip    *plumbing.Reference
	notes  map[string]plumbing.Hash
	others map[string]object.TreeEntry
}

func (n *Notes) load() (*notesTree, error) {
	t := &notesTree{
		notes:  map[string]plumbing.Hash{},
		others: map[string]object.TreeEntry{},
	}

	ref, err := n.storer.Reference(n.ref)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return t, nil
	}
	if err != nil {
		return nil, err
	}
	t.tip = ref

	c, err := object.GetCommit(n.storer, ref.Hash())
	if err != nil {
		return nil, fmt.Errorf("notes ref %s: %w", n.ref, err)
	}
	tree, err := c.Tree()
	if err != nil {
		return nil, err
	}

	walker := object.NewTreeWalker(tree, true, nil)
	defer walker.Close()
	for {
		path, entry, err := walker.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if entry.Mode == filemode.Dir {
			continue
		}

		name := strings.ReplaceAll(path, "/", "")
		if plumbing.IsHash(name) {
			t.notes[name] = entry.Hash
			continue
		}
		t.others[path] = entry
	}

	return t, nil
}

func (n *Notes) commit(t *notesTree, sig object.Signature, message string) error {
	files := make(map[string]object.TreeEntry, len(t.notes)+len(t.others))
	for path, entry := range t.others {
		files[path] = entry
	}
	for name, h := range t.notes {
		files[name] = object.TreeEntry{Mode: filemode.Regular, Hash: h}
	}

	treeHash, err := writeTree(n.storer, files)
	if err != nil {
		return err
	}

	c := &object.Commit{
		Author:    sig,
		Committer: sig,
		Message:   message,
		TreeHash:  treeHash,
	}
	if t.tip != nil {
		c.ParentHashes = []plumbing.Hash{t.tip.Hash()}
	}

	obj := n.storer.NewEncodedObject()
	if err := c.Encode(obj); err != nil {
		return err
	}
	h, err := n.storer.SetEncodedObject(obj)
	if err != nil {
		return err
	}

	return n.storer.CheckAndSetReference(plumbing.NewHashReference(n.ref, h), t.tip)
}

// writeTree stores the files, keyed by slash-separated path, as a tree and
// the subtrees it needs, and returns the hash of the top tree.
func writeTree(s storage.Storer, files map[string]object.TreeEntry) (plumbing.Hash, error) {
	entries := make([]object.TreeEntry, 0, len(files))
	dirs := map[string]map[string]object.TreeEntry{}
	for path, entry := range files {
		dir, rest, nested := strings.Cut(path, "/")
		if !nested {
			entry.Name = path
			entries = append(entries, entry)
			continue
		}
		if dirs[dir] == nil {
			dirs[dir] = map[string]object.TreeEntry{}
		}
		dirs[dir][rest] = entry
	}

	for name, sub := range dirs {
		h, err := writeTree(s, sub)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		entries = append(entries, object.TreeEntry{Name: name, Mode: filemode.Dir, Hash: h})
	}
	sort.Sort(object.TreeEntrySorter(entries))

	obj := s.NewEncodedObject()
	if err := (&object.Tree{Entries: entries}).Encode(obj); err != nil {
		return plumbing.ZeroHash, err
	}

	return s.SetEncodedObject(obj)
}

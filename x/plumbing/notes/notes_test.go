package notes

import (
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-billy/v6/osfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/internal/test/gitenv"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/storage/filesystem"
	"github.com/go-git/go-git/v6/storage/memory"
)

const testRef plumbing.ReferenceName = "refs/notes/test"

var (
	target = plumbing.NewHash("a94a8fe5ccb19ba61c4c0873d391e987982fbbd3")
	sig    = object.Signature{Name: "go-git", Email: "go-git@example.com", When: time.Unix(1700000000, 0)}
)

func TestGetWithoutNotesRef(t *testing.T) {
	t.Parallel()

	_, err := New(memory.NewStorage(), testRef).Get(target)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestSetThenGet(t *testing.T) {
	t.Parallel()

	n := New(memory.NewStorage(), testRef)
	require.NoError(t, n.Set(target, []byte("hello\n"), sig))

	got, err := n.Get(target)
	require.NoError(t, err)
	assert.Equal(t, "hello\n", string(got))

	_, err = n.Get(plumbing.NewHash("0000000000000000000000000000000000000001"))
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestSetReplacesNoteAndKeepsHistory(t *testing.T) {
	t.Parallel()

	s := memory.NewStorage()
	n := New(s, testRef)
	require.NoError(t, n.Set(target, []byte("first"), sig))
	first, err := s.Reference(testRef)
	require.NoError(t, err)

	require.NoError(t, n.Set(target, []byte("second"), sig))

	got, err := n.Get(target)
	require.NoError(t, err)
	assert.Equal(t, "second", string(got))

	second, err := s.Reference(testRef)
	require.NoError(t, err)
	c, err := object.GetCommit(s, second.Hash())
	require.NoError(t, err)
	assert.Equal(t, []plumbing.Hash{first.Hash()}, c.ParentHashes)
}

func TestRemove(t *testing.T) {
	t.Parallel()

	n := New(memory.NewStorage(), testRef)
	require.NoError(t, n.Set(target, []byte("hello"), sig))
	require.NoError(t, n.Remove(target, sig))

	_, err := n.Get(target)
	assert.ErrorIs(t, err, ErrNotFound)
	assert.ErrorIs(t, n.Remove(target, sig), ErrNotFound)
}

// Git splits note names into fan-out directories once a notes tree grows
// large, so a note can live at "a9/4a8f…" rather than "a94a8f…".
func TestGetFindsFannedOutNote(t *testing.T) {
	t.Parallel()

	s := memory.NewStorage()
	name := target.String()
	setNotesTree(t, s, map[string]object.TreeEntry{
		name[:2] + "/" + name[2:]: {Mode: filemode.Regular, Hash: storeBlob(t, s, "fanned out")},
		"README":                  {Mode: filemode.Regular, Hash: storeBlob(t, s, "not a note")},
	})

	n := New(s, testRef)
	got, err := n.Get(target)
	require.NoError(t, err)
	assert.Equal(t, "fanned out", string(got))

	other := plumbing.NewHash("0000000000000000000000000000000000000001")
	require.NoError(t, n.Set(other, []byte("flat"), sig))

	got, err = n.Get(target)
	require.NoError(t, err)
	assert.Equal(t, "fanned out", string(got))

	ref, err := s.Reference(testRef)
	require.NoError(t, err)
	c, err := object.GetCommit(s, ref.Hash())
	require.NoError(t, err)
	tree, err := c.Tree()
	require.NoError(t, err)
	_, err = tree.FindEntry("README")
	assert.NoError(t, err, "files that are not notes must survive a write")
}

func TestCompatibleWithGit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "commit", "-q", "--allow-empty", "-m", "init")
	head := plumbing.NewHash(runGit(t, dir, "rev-parse", "HEAD"))

	s := filesystem.NewStorage(osfs.New(dir+"/.git", osfs.WithBoundOS()), cache.NewObjectLRUDefault())
	n := New(s, testRef)

	require.NoError(t, n.Set(head, []byte("from go-git\n"), sig))
	assert.Equal(t, "from go-git", runGit(t, dir, "notes", "--ref="+testRef.String(), "show", "HEAD"))

	runGit(t, dir, "notes", "--ref="+testRef.String(), "add", "-f", "-m", "from git", "HEAD")
	got, err := n.Get(head)
	require.NoError(t, err)
	assert.Equal(t, "from git\n", string(got))

	runGit(t, dir, "fsck", "--no-progress")
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()

	cmd := gitenv.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s: %s", strings.Join(args, " "), out)

	return strings.TrimSpace(string(out))
}

func storeBlob(t *testing.T, s storage.Storer, content string) plumbing.Hash {
	t.Helper()

	obj := s.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)
	w, err := obj.Writer()
	require.NoError(t, err)
	_, err = w.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	h, err := s.SetEncodedObject(obj)
	require.NoError(t, err)

	return h
}

func setNotesTree(t *testing.T, s storage.Storer, files map[string]object.TreeEntry) {
	t.Helper()

	treeHash, err := writeTree(s, files)
	require.NoError(t, err)

	obj := s.NewEncodedObject()
	require.NoError(t, (&object.Commit{Author: sig, Committer: sig, TreeHash: treeHash}).Encode(obj))
	h, err := s.SetEncodedObject(obj)
	require.NoError(t, err)
	require.NoError(t, s.SetReference(plumbing.NewHashReference(testRef, h)))
}

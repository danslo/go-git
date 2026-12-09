package filesystem_test

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-billy/v6/osfs"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/internal/test/gitenv"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/storage/filesystem"
)

// objectsRepo is a repository whose objects git changes while a Storage
// has it open, as another process would.
type objectsRepo struct {
	dir    string
	storer *filesystem.Storage
}

func newObjectsRepo(t *testing.T) *objectsRepo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not found: %v", err)
	}

	r := &objectsRepo{dir: t.TempDir()}
	r.git(t, "init", "-q")
	r.storer = filesystem.NewStorage(osfs.New(filepath.Join(r.dir, ".git"), osfs.WithBoundOS()), cache.NewObjectLRUDefault())
	t.Cleanup(func() { _ = r.storer.Close() })

	return r
}

func (r *objectsRepo) git(t *testing.T, args ...string) string {
	t.Helper()
	args = append([]string{"-C", r.dir, "-c", "gc.auto=0", "-c", "maintenance.auto=false"}, args...)
	out, err := gitenv.Command("git", args...).CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

func (r *objectsRepo) commit(t *testing.T, msg string) plumbing.Hash {
	t.Helper()
	r.git(t, "-c", "user.name=a", "-c", "user.email=a@example.com",
		"commit", "-q", "--allow-empty", "-m", msg)
	return plumbing.NewHash(r.git(t, "rev-parse", "HEAD"))
}

func (r *objectsRepo) packs(t *testing.T) []string {
	t.Helper()
	packs, err := filepath.Glob(filepath.Join(r.dir, ".git", "objects", "pack", "*.pack"))
	require.NoError(t, err)
	return packs
}

func (r *objectsRepo) requireFound(t *testing.T, h plumbing.Hash) {
	t.Helper()
	require.NoFileExists(t, filepath.Join(r.dir, ".git", "objects", h.String()[:2], h.String()[2:]),
		"%s should only be packed", h)

	_, err := r.storer.EncodedObject(plumbing.CommitObject, h)
	require.NoError(t, err, "EncodedObject")
	_, err = r.storer.EncodedObjectSize(h)
	require.NoError(t, err, "EncodedObjectSize")
	typ, err := r.storer.EncodedObjectType(h)
	require.NoError(t, err, "EncodedObjectType")
	require.Equal(t, plumbing.CommitObject, typ)
	_, err = r.storer.DeltaObject(plumbing.AnyObject, h)
	require.NoError(t, err, "DeltaObject")
}

// Objects git packs after the pack index was loaded, as git gc or git fetch
// do, are found: like git, a lookup that misses looks for new packs before it
// reports the object missing.
func TestObjectsPackedByGit(t *testing.T) {
	t.Parallel()
	r := newObjectsRepo(t)

	loadsIndex := r.commit(t, "read before the repack")
	_, err := r.storer.EncodedObject(plumbing.CommitObject, loadsIndex)
	require.NoError(t, err)

	packed := r.commit(t, "packed by git")
	r.git(t, "repack", "-d", "-q")
	require.Len(t, r.packs(t), 1)

	r.requireFound(t, packed)
}

// Objects git moves to a new pack, deleting the pack they were indexed in,
// as git gc or git repack -a -d do, are found in the new pack.
func TestObjectsRepackedByGit(t *testing.T) {
	t.Parallel()
	r := newObjectsRepo(t)

	moved := r.commit(t, "moved to a new pack")
	r.git(t, "repack", "-d", "-q")
	require.NoError(t, r.storer.Reindex())
	old := r.packs(t)
	require.Len(t, old, 1)

	added := r.commit(t, "added to the new pack")
	r.git(t, "repack", "-a", "-d", "-q")
	require.NoFileExists(t, old[0])

	r.requireFound(t, moved)
	r.requireFound(t, added)
}

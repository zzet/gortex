package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/pathkey"
)

// ErrPhysicalBatchConflict distinguishes lost checkout authority from a
// coordinator that has not activated yet or a cancelled acquisition.
var ErrPhysicalBatchConflict = errors.New("indexer: physical batch checkout proof does not match")

// CheckoutBatchProof is private journal evidence, not a route or an admission
// credential. Reopening a journal must prove every field from the live checkout.
type CheckoutBatchProof struct {
	CheckoutID           string `json:"checkout_id"`
	Incarnation          string `json:"incarnation"`
	Root                 string `json:"root"`
	RootIdentity         string `json:"root_identity"`
	FamilyID             string `json:"family_id"`
	AdminName            string `json:"admin_name"`
	GitDir               string `json:"git_dir"`
	GitDirIdentity       string `json:"git_dir_identity"`
	CommonDir            string `json:"common_dir"`
	CommonDirIdentity    string `json:"common_dir_identity"`
	GitMarkerIdentity    string `json:"git_marker_identity"`
	GitMarkerSHA256      string `json:"git_marker_sha256"`
	CommonMarkerAbsent   bool   `json:"common_marker_absent"`
	CommonMarkerIdentity string `json:"common_marker_identity"`
	CommonMarkerSHA256   string `json:"common_marker_sha256"`
	HeadRef              string `json:"head_ref"`
	HeadDetached         bool   `json:"head_detached"`
	HeadCommit           string `json:"head_commit"`
	HeadTree             string `json:"head_tree"`
}

// Valid checks completeness without consulting any journal-supplied path.
func (p CheckoutBatchProof) Valid() bool {
	if p.CheckoutID == "" || p.Incarnation == "" || p.FamilyID == "" || p.AdminName == "" ||
		p.RootIdentity == "" || p.GitDirIdentity == "" || p.CommonDirIdentity == "" || p.GitMarkerIdentity == "" ||
		(p.HeadRef == "") != p.HeadDetached || (len(p.HeadCommit) != 40 && len(p.HeadCommit) != 64) ||
		!batchHex(p.HeadCommit, len(p.HeadCommit)) || !batchHex(p.HeadTree, len(p.HeadCommit)) || !batchHex(p.GitMarkerSHA256, 2*sha256.Size) {
		return false
	}
	for _, path := range [...]string{p.Root, p.GitDir, p.CommonDir} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return false
		}
	}
	if p.CommonMarkerAbsent {
		return p.GitDir == p.CommonDir && p.GitDirIdentity == p.CommonDirIdentity && p.CommonMarkerIdentity == "" && p.CommonMarkerSHA256 == ""
	}
	return p.CommonMarkerIdentity != "" && batchHex(p.CommonMarkerSHA256, 2*sha256.Size)
}

func batchHex(s string, size int) bool {
	if len(s) != size {
		return false
	}
	var nonzero bool
	for i := range len(s) {
		b := s[i]
		if (b < '0' || b > '9') && (b < 'a' || b > 'f') {
			return false
		}
		nonzero = nonzero || b != '0'
	}
	return nonzero
}

// The file witness is only a shortcut on this live lease. It never substitutes
// for a fresh checkout and marker check, and is never restored from disk.
// The mutation owns its witness under m.mu; a queued ticket owns a copy.
type physicalBatchLease struct {
	proof   CheckoutBatchProof
	head    gitstate.HeadEvidence
	byValue bool
}

func (c *CheckoutCoordinator) capturePhysicalBatch(ctx context.Context, checkout store_sqlite.Checkout, rootInfo os.FileInfo, previous *physicalBatchLease) (physicalBatchLease, error) {
	var lease physicalBatchLease
	family, found, err := c.catalog.GetRepositoryFamily(ctx, checkout.FamilyID)
	if err != nil {
		return lease, err
	}
	if !found || c.checkoutID != checkout.CheckoutID || c.familyID != checkout.FamilyID || checkout.GitDir == "" || family.CommonDirIdentity == "" {
		return lease, ErrPhysicalBatchConflict
	}
	// The coordinator's sampler caches its Git directories. Resolve the markers
	// independently, including on the fast path where HEAD itself did not move.
	root := pathkey.CanonicalExistingRoot(checkout.RootPath)
	var dirs gitstate.FamilyMarker
	var combinedHead gitstate.HEADState
	combinedHeadReady := false
	if previous != nil && previous.byValue {
		// With no reliable change stamps (notably on Windows), reconfirm
		// the live HEAD and ref bytes instead of spawning Git per rename.
		// readAdministration below still reproves every directory and marker.
		pinned := previous.proof
		dirs = gitstate.FamilyMarker{Root: pinned.Root, GitDir: pinned.GitDir, CommonDir: pinned.CommonDir, AdminName: pinned.AdminName}
		lease.byValue = dirs.ConfirmsPinnedHead(pinned.HeadRef, pinned.HeadCommit)
	}
	if !lease.byValue {
		// Windows has no change stamps and rechecks HEAD with a second Git
		// sample, so the first one can share the marker's process.
		if runtime.GOOS == "windows" {
			dirs, combinedHead, combinedHeadReady = gitstate.ResolveFamilyMarkerAndHead(ctx, root)
		}
		if !combinedHeadReady {
			dirs, err = gitstate.ResolveFamilyMarker(ctx, root)
			if err != nil {
				return lease, physicalBatchWitnessError(ctx, err)
			}
		}
	}
	if dirs.AdminName != checkout.AdminName || !sameMutationRoot(root, dirs.Root) || !sameMutationRoot(checkout.GitDir, dirs.GitDir) || !sameMutationRoot(family.CommonDirIdentity, dirs.CommonDir) {
		return lease, fmt.Errorf("%w: Git administrative directories changed", ErrPhysicalBatchConflict)
	}
	p := &lease.proof
	p.CheckoutID, p.Incarnation, p.Root = checkout.CheckoutID, checkout.Incarnation, root
	p.FamilyID, p.AdminName = checkout.FamilyID, checkout.AdminName
	// Re-resolve by-value witnesses too: a parent symlink can change the
	// canonical paths a recovered lease will compare without changing file IDs.
	p.GitDir, p.CommonDir = pathkey.CanonicalExistingRoot(dirs.GitDir), pathkey.CanonicalExistingRoot(dirs.CommonDir)
	if err := p.readAdministration(rootInfo); err != nil {
		return lease, physicalBatchWitnessError(ctx, err)
	}
	// The stamp covers the packed-refs scan, not loose replacements, Git
	// configuration or the environment. Recheck those on every stamped fence.
	canPin := lease.byValue || dirs.HeadPinAllowed()
	if previous != nil && canPin && (lease.byValue || previous.head.Unchanged()) {
		lease.head = previous.head
		p.HeadRef, p.HeadDetached = previous.proof.HeadRef, previous.proof.HeadDetached
		p.HeadCommit, p.HeadTree = previous.proof.HeadCommit, previous.proof.HeadTree
		return lease, ctx.Err()
	}
	lease.head = dirs.CaptureHeadEvidence()
	head := combinedHead
	if !combinedHeadReady || lease.head.Usable() {
		// A usable stamp proves only samples taken after it, and nothing
		// samples HEAD again below.
		head, err = gitstate.SampleHEAD(ctx, root)
		if err != nil {
			return lease, physicalBatchWitnessError(ctx, err)
		}
	}
	if !lease.head.Usable() {
		again, err := gitstate.SampleHEAD(ctx, root)
		if err != nil {
			return lease, physicalBatchWitnessError(ctx, err)
		}
		if again != head {
			// A cancelled Git call leaves a sample incomplete. That says
			// nothing about HEAD, and a conflict would be permanent.
			return lease, physicalBatchWitnessError(ctx, errors.New("inconsistent HEAD samples"))
		}
	}
	// Never cache a tree sampled under replacement semantics: even removing
	// a loose replacement can change that tree without changing HEAD's stamps.
	confirmed := canPin && dirs.ConfirmsPinnedHead(head.Ref, head.CommitOID)
	after := *p
	if err := after.readAdministration(rootInfo); err != nil {
		return lease, physicalBatchWitnessError(ctx, err)
	}
	if lease.head.Usable() && !lease.head.Unchanged() {
		return lease, fmt.Errorf("%w: HEAD moved during capture", ErrPhysicalBatchConflict)
	}
	if after != *p {
		return lease, fmt.Errorf("%w: checkout moved during HEAD capture", ErrPhysicalBatchConflict)
	}
	if ctx.Err() != nil {
		return lease, ctx.Err()
	}
	if !confirmed {
		lease.head = gitstate.HeadEvidence{}
	} else {
		lease.byValue = !lease.head.Usable()
	}
	p.HeadRef, p.HeadDetached, p.HeadCommit, p.HeadTree = head.Ref, head.Detached, head.CommitOID, head.TreeOID
	if !p.Valid() {
		return lease, fmt.Errorf("%w: incomplete checkout or HEAD evidence", ErrPhysicalBatchConflict)
	}
	return lease, nil
}

func physicalBatchWitnessError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("%w: %w", ErrPhysicalBatchConflict, err)
}

func (p *CheckoutBatchProof) readAdministration(rootInfo os.FileInfo) error {
	var err error
	if p.RootIdentity, err = batchDirectoryIdentity(p.Root, rootInfo); err != nil {
		return err
	}
	if p.GitDirIdentity, err = batchDirectoryIdentity(p.GitDir, nil); err != nil {
		return err
	}
	if p.CommonDirIdentity, err = batchDirectoryIdentity(p.CommonDir, nil); err != nil {
		return err
	}
	marker, id, sum, err := readBatchMarker(filepath.Join(p.Root, ".git"))
	if err != nil {
		return err
	}
	if marker.absent || !observationMarkerNames(marker, p.Root, p.GitDir) {
		return errors.New(".git no longer names the selected checkout")
	}
	p.GitMarkerIdentity, p.GitMarkerSHA256 = id, sum
	common, id, sum, err := readBatchMarker(filepath.Join(p.GitDir, "commondir"))
	if err != nil {
		return err
	}
	if !observationCommonMarkerNames(common, gitstate.FamilyMarker{GitDir: p.GitDir, CommonDir: p.CommonDir}) {
		return errors.New("commondir no longer names the selected family")
	}
	p.CommonMarkerAbsent, p.CommonMarkerIdentity, p.CommonMarkerSHA256 = common.absent, id, sum
	return nil
}

func batchDirectoryIdentity(path string, expected os.FileInfo) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	id := gitstate.OpenDirectoryIdentity(f)
	named, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if id == "" || !named.IsDir() || !os.SameFile(info, named) || (expected != nil && !os.SameFile(info, expected)) {
		return "", fmt.Errorf("cannot prove directory %q", path)
	}
	return id, nil
}

func readBatchMarker(path string) (checkoutObservationMarker, string, string, error) {
	var marker checkoutObservationMarker
	named, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return checkoutObservationMarker{absent: true}, "", "", nil
	}
	if err != nil {
		return marker, "", "", err
	}
	if !named.Mode().IsRegular() && !named.IsDir() {
		return marker, "", "", fmt.Errorf("unsafe Git marker %q", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return marker, "", "", err
	}
	defer f.Close()
	marker, err = readOpenObservationMarker(f)
	if err != nil {
		return marker, "", "", err
	}
	var id string
	if marker.info.IsDir() {
		id = gitstate.OpenDirectoryIdentity(f)
	} else {
		id = gitstate.OpenFileIdentity(f)
	}
	current, err := os.Lstat(path)
	if err != nil {
		return marker, "", "", err
	}
	if id == "" || !os.SameFile(named, marker.info) || !os.SameFile(current, marker.info) {
		return marker, "", "", fmt.Errorf("cannot prove Git marker %q", path)
	}
	sum := sha256.Sum256(marker.bytes)
	return marker, id, hex.EncodeToString(sum[:]), nil
}

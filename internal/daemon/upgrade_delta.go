package daemon

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/lib/updatedelta"
	"github.com/lumenlanai/kite/wire"
)

func currentBinarySHA(path string) (string, []byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("%x", sha256.Sum256(b)), b, nil
}

func updatePart(base, asset, name, targetSHA, downloadSHA, dir string) string {
	suffix := base + "/" + name + "\n" + strings.ToLower(targetSHA)
	if name != asset {
		suffix += "\n" + strings.ToLower(downloadSHA)
	}
	id := sha256.Sum256([]byte(suffix))
	return filepath.Join(dir, fmt.Sprintf("kite-update-%x.part", id[:16]))
}

func verifyDownloadedFile(path, expected string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sum, err := release.SHA256Hex(f)
	if err != nil {
		return err
	}
	if !strings.EqualFold(sum, expected) {
		_ = os.Remove(path)
		return fmt.Errorf("download digest mismatch")
	}
	return nil
}

// tryPatch and tryPack verify the download before decoding. The decoded bytes
// stay separate until verified against the binary digest in the signed manifest.
func (e *upgradeExecutor) tryPatch(m *release.Manifest, base, asset, dir, dest string, p release.PatchArtifact, old []byte) (int64, string, error) {
	path := updatePart(base, asset, p.File, m.Artifacts[asset], p.SHA256, dir)
	n, err := e.downloadToFile(base+"/"+p.File, path, 64<<20, p.SHA256)
	if err == nil {
		err = verifyDownloadedFile(path, p.SHA256)
	}
	if err != nil {
		return n, "patch_fetch_failed", err
	}
	in, err := os.Open(path)
	if err != nil {
		return n, "patch_apply_failed", err
	}
	defer in.Close()
	out, err := os.OpenFile(dest+".dec", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return n, "patch_apply_failed", err
	}
	_, err = updatedelta.ApplyPatch(old, in, out, maxDaemonBinary)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(dest + ".dec")
		return n, "patch_apply_failed", err
	}
	if err = verifyDownloadedFile(dest+".dec", m.Artifacts[asset]); err != nil {
		_ = os.Remove(dest + ".dec")
		return n, "patch_mismatch", err
	}
	if err = os.Rename(dest+".dec", dest); err != nil {
		_ = os.Remove(dest + ".dec")
		return n, "patch_apply_failed", err
	}
	return n, "", nil
}
func (e *upgradeExecutor) tryPack(m *release.Manifest, base, asset, dir, dest string, p release.PackedArtifact) (int64, string, error) {
	path := updatePart(base, asset, p.File, m.Artifacts[asset], p.SHA256, dir)
	n, err := e.downloadToFile(base+"/"+p.File, path, maxDaemonBinary, p.SHA256)
	if err == nil {
		err = verifyDownloadedFile(path, p.SHA256)
	}
	if err != nil {
		return n, "pack_fetch_failed", err
	}
	in, err := os.Open(path)
	if err != nil {
		return n, "pack_decode_failed", err
	}
	defer in.Close()
	out, err := os.OpenFile(dest+".dec", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return n, "pack_decode_failed", err
	}
	_, err = updatedelta.Decompress(in, out, maxDaemonBinary)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(dest + ".dec")
		return n, "pack_decode_failed", err
	}
	if err = verifyDownloadedFile(dest+".dec", m.Artifacts[asset]); err != nil {
		_ = os.Remove(dest + ".dec")
		return n, "pack_mismatch", err
	}
	if err = os.Rename(dest+".dec", dest); err != nil {
		_ = os.Remove(dest + ".dec")
		return n, "pack_decode_failed", err
	}
	return n, "", nil
}
func (e *upgradeExecutor) fetchFull(m *release.Manifest, base, asset, dest string) (int64, upgradeOutcome) {
	n, err := e.downloadToFile(base+"/"+asset, dest, maxDaemonBinary, m.Artifacts[asset])
	if err != nil {
		e.auditf("warn", "binary-fetch-failed", err.Error())
		e.auditf("warn", "download-retry-wait", downloadReasonUnfinished)
		return n, outcomeDownloadRetry
	}
	f, err := os.Open(dest)
	if err == nil {
		var sum string
		sum, err = release.SHA256Hex(f)
		_ = f.Close()
		if err == nil {
			err = m.VerifyArtifact(asset, sum)
		}
	}
	if err != nil {
		_ = os.Remove(dest)
		e.auditf("alert", "artifact-mismatch", err.Error())
		return n, outcomeFailed
	}
	return n, outcomeApplied
}
func (e *upgradeExecutor) fetchVerified(m *release.Manifest, base, asset, dir string, noDelta bool) (string, string, int64, upgradeOutcome) {
	if err := m.ValidateDeltaNames(); err != nil {
		e.auditf("alert", "manifest-parse-failed", err.Error())
		return "", "", 0, outcomeFailed
	}
	if _, ok := m.Artifacts[asset]; !ok {
		e.auditf("alert", "artifact-mismatch", asset)
		return "", "", 0, outcomeFailed
	}
	dest := updatePart(base, asset, asset, m.Artifacts[asset], m.Artifacts[asset], dir)
	keep := map[string]bool{dest: true}
	if p, ok := m.PackedFor(asset); ok {
		keep[updatePart(base, asset, p.File, m.Artifacts[asset], p.SHA256, dir)] = true
	}
	for _, p := range m.Patches[asset] {
		keep[updatePart(base, asset, p.File, m.Artifacts[asset], p.SHA256, dir)] = true
	}
	removeOtherUpdateParts(dir, keep, e.log)
	var total int64
	if noDelta {
		e.auditf("warn", wire.UpgradeEventDeltaFallback, "delta_disabled")
	} else {
		sha, old, err := currentBinarySHA(e.installPath)
		if p, ok := m.PatchFor(asset, sha); err == nil && ok {
			n, reason, err := e.tryPatch(m, base, asset, dir, dest, p, old)
			total += n
			if err == nil {
				return dest, wire.UpdateDownloadDelta, total, outcomeApplied
			}
			e.auditf("warn", wire.UpgradeEventDeltaFallback, reason)
		} else {
			e.auditf("warn", wire.UpgradeEventDeltaFallback, "patch_missing")
		}
	}
	if p, ok := m.PackedFor(asset); ok {
		n, reason, err := e.tryPack(m, base, asset, dir, dest, p)
		total += n
		if err == nil {
			return dest, wire.UpdateDownloadCompressed, total, outcomeApplied
		}
		e.auditf("warn", wire.UpgradeEventPackFallback, reason)
	} else {
		e.auditf("warn", wire.UpgradeEventPackFallback, "pack_missing")
	}
	n, result := e.fetchFull(m, base, asset, dest)
	return dest, wire.UpdateDownloadFull, total + n, result
}

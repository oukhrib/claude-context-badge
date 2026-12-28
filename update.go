package main

// Automatic updates, off until "Update Automatically" is turned on in the menu. Every few hours Context Badge
// then asks GitHub for the latest release's update.p7: the release's version and each download's SHA-256,
// signed with the Developer ID certificate that also signs the macOS app (build.sh). Only a newer version
// signed that way is downloaded, checked, put in this copy's place (installUpdate, per platform) and started.
// Nobody who could merely change the release on GitHub can get code of theirs onto a computer this way.

import (
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/asn1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/smallstep/pkcs7"
)

const (
	updateEvery = 6 * time.Hour
	updateRetry = 30 * time.Minute // after a failed check
	updateTeam  = "H8G889T346"     // the Apple developer team that signs Context Badge
	maxDownload = 200 << 20
)

var (
	// releasesURL: CTX_BADGE_RELEASES changes it for tests (what it serves still has to be signed).
	releasesURL = envOr("CTX_BADGE_RELEASES", "https://github.com/oukhrib/claude-context-badge/releases")

	autoUpdateFlag = filepath.Join(stateDir, "auto-update")  // exists: updates are on
	updatedFile    = filepath.Join(stateDir, "updated-from") // left for the new version to find as it starts
	updateDir      = filepath.Join(stateDir, "update")

	//go:embed assets/apple-root-ca.cer
	appleRootCA []byte

	updateWake  = make(chan struct{}, 1)
	updateError atomic.Value // string: why the last update couldn't be installed
	quitSelf    func()       // set by the UI
)

// updateInfo is what update.p7 says of a release.
type updateInfo struct {
	Version string                `json:"version"`
	Files   map[string]updateFile `json:"files"`
}

type updateFile struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// ── The switch in the menu ──

func autoUpdateOn() bool { return fileExists(autoUpdateFlag) }

func setAutoUpdate(on bool) {
	updateError.Store("")
	if !on {
		os.Remove(autoUpdateFlag)
		setNotice("")
		logf("automatic updates: off")
		return
	}
	if err := os.WriteFile(autoUpdateFlag, nil, 0o644); err != nil {
		logf("automatic updates: %v", err)
		return
	}
	logf("automatic updates: on")
	if serving.Load() {
		setNotice("Checking for updates…")
	}
	select {
	case updateWake <- struct{}{}: // check now
	default:
	}
}

// updateWatch checks for updates while they are on.
func updateWatch() {
	var next time.Time
	logged := ""
	for {
		asked := false
		select {
		case <-updateWake:
			asked = true
		case <-time.After(time.Minute): // by the clock on the wall: a computer that slept checks soon after
		}
		if !autoUpdateOn() || !serving.Load() || !asked && time.Now().Round(0).Before(next) {
			continue
		}
		if !asked && time.Since(time.Unix(0, lastRulesPage.Load())) < 5*time.Minute {
			continue // Color Rules may be open: don't close it
		}
		next = time.Now().Round(0).Add(updateEvery)
		latest, err := update()
		switch {
		case err != nil:
			if err.Error() != logged { // offline, say: once, not at every try
				logf("update: %v", err)
			}
			if failed, _ := updateError.Load().(string); failed != "" {
				break // found one, but couldn't install it: no use downloading it again soon
			}
			next = time.Now().Round(0).Add(updateRetry)
			if asked {
				setNotice("Couldn't check for updates: will try again")
			}
		case latest == "" && asked:
			setNotice("Up to date")
		}
		logged = ""
		if err != nil {
			logged = err.Error()
		}
		updateStatus()
	}
}

// update installs the latest release if it is newer than this one, and returns its version. This copy then
// quits for the new one.
func update() (string, error) {
	info, err := latestRelease()
	if err != nil {
		return "", err
	}
	updateError.Store("")
	if !newer(info.Version, version) {
		return "", nil
	}
	logf("updating from %s to %s", version, info.Version)
	file, err := download(info)
	if err == nil {
		err = installUpdate(file, info.Version)
	}
	os.RemoveAll(updateDir)
	if err == nil {
		os.WriteFile(updatedFile, []byte(version), 0o644)
		err = restartSelf() // the new version, once this one has quit
	}
	if err != nil {
		updateError.Store(fmt.Sprintf("Couldn't update to %s: see the log", info.Version))
		return "", fmt.Errorf("%s: %w", info.Version, err)
	}
	logf("installed %s; starting it", info.Version)
	quitSelf()
	return info.Version, nil
}

// justUpdated: the version this one replaced, the first time it starts; else "".
func justUpdated() string {
	b, err := os.ReadFile(updatedFile)
	if err != nil {
		return ""
	}
	os.Remove(updatedFile)
	logf("updated from %s to %s", b, version)
	setNotice("Updated to " + version)
	return string(b)
}

// newer: version a (1.2.3) comes after b. A version that isn't three numbers (a development build's) is
// neither newer nor older.
func newer(a, b string) bool {
	x, okX := versionParts(a)
	y, okY := versionParts(b)
	return okX && okY && slices.Compare(x, y) > 0
}

func versionParts(v string) ([]int, bool) {
	parts := strings.Split(v, ".")
	out := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.ParseUint(p, 10, 31)
		if err != nil {
			return nil, false
		}
		out[i] = int(n)
	}
	return out, len(out) == 3
}

// ── What the release says, and its signature ──

func fetch(url string, max int64, w io.Writer) (int64, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "ContextBadge") // nothing about this computer or its user
	c := http.Client{Timeout: 15 * time.Minute}
	res, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return 0, os.ErrNotExist
	}
	if res.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("%s: %s", url, res.Status)
	}
	n, err := io.Copy(w, io.LimitReader(res.Body, max+1))
	if err == nil && n > max {
		err = fmt.Errorf("%s: larger than expected", url)
	}
	return n, err
}

func latestRelease() (updateInfo, error) {
	var b strings.Builder
	if _, err := fetch(releasesURL+"/latest/download/update.p7", 1<<20, &b); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return updateInfo{}, errors.New("the latest release has no update.p7")
		}
		return updateInfo{}, err
	}
	return readUpdateInfo([]byte(b.String()))
}

// readUpdateInfo returns what a signed update.p7 (CMS) says, if Context Badge's own developer signed it.
func readUpdateInfo(p7 []byte) (info updateInfo, err error) {
	msg, err := pkcs7.Parse(p7)
	if err != nil {
		return info, fmt.Errorf("update.p7: %w", err)
	}
	if err := msg.Verify(); err != nil { // the signature fits the content and the signer's certificate
		return info, fmt.Errorf("update.p7: %w", err)
	}
	signer := msg.GetOnlySigner()
	if signer == nil {
		return info, errors.New("update.p7: not signed by exactly one certificate")
	}
	if err := checkSigner(signer, msg.Certificates, time.Now()); err != nil {
		return info, fmt.Errorf("update.p7: %w", err)
	}
	if err := json.Unmarshal(msg.Content, &info); err != nil {
		return info, fmt.Errorf("update.p7: %w", err)
	}
	return info, nil
}

// Apple's marks for a Developer ID Application certificate and for the authority that issues them.
var (
	oidDeveloperID   = asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 6, 1, 13}
	oidDeveloperIDCA = asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 6, 2, 6}
)

// checkSigner: cert is a Developer ID Application certificate of our team, issued by Apple (what macOS asks
// of the app itself).
func checkSigner(cert *x509.Certificate, chain []*x509.Certificate, now time.Time) error {
	if !slices.Contains(cert.Subject.OrganizationalUnit, updateTeam) || !hasExtension(cert, oidDeveloperID) {
		return errors.New("not signed by Context Badge's developer")
	}
	root, err := x509.ParseCertificate(appleRootCA)
	if err != nil {
		return err
	}
	roots, between := x509.NewCertPool(), x509.NewCertPool()
	roots.AddCert(root)
	for _, c := range append([]*x509.Certificate{cert}, chain...) {
		// Go doesn't know Apple's marks and refuses a certificate with a critical one.
		c.UnhandledCriticalExtensions = slices.DeleteFunc(c.UnhandledCriticalExtensions, func(id asn1.ObjectIdentifier) bool {
			return id.Equal(oidDeveloperID) || id.Equal(oidDeveloperIDCA)
		})
		if hasExtension(c, oidDeveloperIDCA) {
			between.AddCert(c)
		}
	}
	_, err = cert.Verify(x509.VerifyOptions{Roots: roots, Intermediates: between, CurrentTime: now,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning}})
	return err
}

func hasExtension(c *x509.Certificate, id asn1.ObjectIdentifier) bool {
	for _, e := range c.Extensions {
		if e.Id.Equal(id) {
			return true
		}
	}
	return false
}

// ── The download ──

// download fetches this platform's file of the release into updateDir and checks it.
func download(info updateInfo) (string, error) {
	want, ok := info.Files[updateAsset]
	if !ok || want.Size <= 0 || want.Size > maxDownload {
		return "", fmt.Errorf("no %s in the release", updateAsset)
	}
	os.RemoveAll(updateDir)
	if err := os.MkdirAll(updateDir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(updateDir, updateAsset)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
	if err != nil {
		return "", err
	}
	sum := sha256.New()
	n, err := fetch(releasesURL+"/download/v"+info.Version+"/"+updateAsset, want.Size, io.MultiWriter(f, sum))
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return "", err
	}
	if n != want.Size || hex.EncodeToString(sum.Sum(nil)) != want.SHA256 {
		return "", fmt.Errorf("%s isn't the file the release describes", updateAsset)
	}
	return path, nil
}

// checkRuns: the new program starts on this computer and is the version it should be.
func checkRuns(bin, want string) error {
	out, err := exec.Command(bin, "version").Output()
	if err != nil {
		return fmt.Errorf("the new version doesn't start: %w", err)
	}
	if got := strings.TrimSpace(string(out)); got != want {
		return fmt.Errorf("the download is version %q, not %s", got, want)
	}
	return nil
}

// swap puts next in place of the running program (or app folder) at path, and keeps the old one at old. Both
// are in path's folder. If it can't, the old one goes back.
func swap(path, next, old string) error {
	if err := os.RemoveAll(old); err != nil {
		return err
	}
	if err := os.Rename(path, old); err != nil {
		return err
	}
	if err := os.Rename(next, path); err != nil {
		if back := os.Rename(old, path); back != nil {
			return fmt.Errorf("%w (and couldn't put the old version back: %v; it's at %s)", err, back, old)
		}
		return err
	}
	return nil
}

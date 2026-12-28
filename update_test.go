package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/smallstep/pkcs7"
)

// testdata/update.p7 is signed the way build.sh signs a release's, with the real certificate.
func TestUpdateInfoSignature(t *testing.T) {
	p7, err := os.ReadFile("testdata/update.p7")
	if err != nil {
		t.Fatal(err)
	}
	info, err := readUpdateInfo(p7)
	if err != nil {
		t.Fatal(err)
	}
	if info.Version != "9.8.7" || info.Files["a.zip"] != (updateFile{"00ff", 12}) {
		t.Fatalf("read %+v", info)
	}

	changed := bytes.Replace(p7, []byte("9.8.7"), []byte("9.8.8"), 1)
	if bytes.Equal(changed, p7) {
		t.Fatal("no version to change")
	}
	if _, err := readUpdateInfo(changed); err == nil {
		t.Error("a changed version was accepted")
	}
	if _, err := readUpdateInfo([]byte(`{"version":"9.8.8"}`)); err == nil {
		t.Error("an unsigned file was accepted")
	}
	msg, _ := pkcs7.Parse(p7)
	if err := checkSigner(msg.GetOnlySigner(), msg.Certificates, time.Date(2060, 1, 1, 0, 0, 0, 0, time.UTC)); err == nil {
		t.Error("an expired certificate was accepted")
	}
	// Another file signed with Apple's certificates, e.g. by a developer who isn't us.
	if other := os.Getenv("CTX_TEST_OTHER_P7"); other != "" {
		b, _ := os.ReadFile(other)
		if _, err := readUpdateInfo(b); err == nil {
			t.Error("another certificate of Apple's was accepted")
		} else {
			t.Log("refused as it should:", err)
		}
	}
}

// A certificate that says it is ours, down to Apple's mark, but wasn't issued by Apple.
func TestUpdateInfoForgedSigner(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		Subject:     pkix.Name{CommonName: "Developer ID Application", OrganizationalUnit: []string{updateTeam}},
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		ExtraExtensions: []pkix.Extension{{Id: oidDeveloperID, Critical: true, Value: []byte{5, 0}},
			{Id: oidDeveloperIDCA, Value: []byte{5, 0}}},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	sd, _ := pkcs7.NewSignedData([]byte(`{"version":"99.0.0"}`))
	sd.SetDigestAlgorithm(pkcs7.OIDDigestAlgorithmSHA256)
	if err := sd.AddSigner(cert, key, pkcs7.SignerInfoConfig{}); err != nil {
		t.Fatal(err)
	}
	p7, _ := sd.Finish()
	_, err = readUpdateInfo(p7)
	if err == nil || !strings.Contains(err.Error(), "unknown authority") {
		t.Fatalf("forged signer: %v", err)
	}
}

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"1.2.0", "1.1.2", true}, {"1.10.0", "1.9.9", true}, {"2.0.0", "1.99.99", true},
		{"1.1.2", "1.1.2", false}, {"1.1.1", "1.1.2", false}, {"1.2.0", "dev", false},
		{"1.2", "1.1.2", false}, {"", "1.1.2", false}, {"1.3.0-beta", "1.2.0", false}, {"-1.0.0", "0.0.0", false},
	} {
		if got := newer(c.a, c.b); got != c.want {
			t.Errorf("newer(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

func TestDownload(t *testing.T) {
	oldURL, oldDir := releasesURL, updateDir
	t.Cleanup(func() { releasesURL, updateDir = oldURL, oldDir })
	updateDir = filepath.Join(t.TempDir(), "update")
	body := []byte("the new program")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/download/v1.2.3/"+updateAsset {
			http.NotFound(w, r)
			return
		}
		w.Write(body)
	}))
	defer srv.Close()
	releasesURL = srv.URL
	sum := sha256.Sum256(body)
	good := updateFile{hex.EncodeToString(sum[:]), int64(len(body))}
	try := func(version string, f updateFile) error {
		_, err := download(updateInfo{version, map[string]updateFile{updateAsset: f}})
		return err
	}
	if err := try("1.2.3", good); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(updateDir, updateAsset)); !bytes.Equal(b, body) {
		t.Fatalf("downloaded %q", b)
	}
	if try("1.2.3", updateFile{strings.Repeat("0", 64), good.Size}) == nil {
		t.Error("another file was accepted")
	}
	if try("1.2.3", updateFile{good.SHA256, good.Size - 1}) == nil {
		t.Error("a larger file was accepted")
	}
	if try("1.2.4", good) == nil {
		t.Error("a missing file was accepted")
	}
	if _, err := download(updateInfo{"1.2.3", nil}); err == nil {
		t.Error("a release without this platform's file was accepted")
	}
}

func TestSwap(t *testing.T) {
	dir := t.TempDir()
	cur, next, old := filepath.Join(dir, "app"), filepath.Join(dir, "app.new"), filepath.Join(dir, "app.old")
	os.WriteFile(cur, []byte("1"), 0o755)
	os.WriteFile(next, []byte("2"), 0o755)
	os.WriteFile(old, []byte("0"), 0o755) // left by an earlier update
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
	if err := swap(cur, next, old); err != nil || read(cur) != "2" || read(old) != "1" {
		t.Fatalf("swap: %v, now %q, old %q", err, read(cur), read(old))
	}
	if err := swap(cur, next, old); err == nil || read(cur) != "2" { // no new one: the current one stays
		t.Fatalf("swap without a new file: %v, now %q", err, read(cur))
	}
}

// The menu tells to reopen Claude while it still runs an older badge.
func TestOldBadgeNoticed(t *testing.T) {
	useTempState(t)
	const host = "127.0.0.1:47821"
	claude := map[string]string{"Origin": "https://claude.ai"}
	lastOldBadge.Store(0)
	request("GET", "/badge?v="+badgeID(defaultBadge), host, claude, "")
	if lastOldBadge.Load() != 0 {
		t.Error("the current badge counts as old")
	}
	request("GET", "/badge", host, claude, "") // 1.1.2 and earlier
	if lastOldBadge.Load() == 0 {
		t.Error("an older badge isn't noticed")
	}
	if !bytes.Contains(injection(defaultBadge), []byte("window.__ctxBadgeStarted='"+badgeID(defaultBadge)+"'")) {
		t.Error("the badge isn't told which one it is")
	}
}

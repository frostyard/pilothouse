package packaging

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// These tests drive fetch_image through its real download boundary: the shell
// library is sourced by bash and talks HTTPS to a local TLS server through the
// real curl, against a pinned table redirected by VM_IMAGES_ENV. They are the
// only tests that execute any part of the harness; the structural guards in
// vm_harness_test.go remain read-only over the same files.
//
// The regression they pin is issue #299 / CI job 143614267375: a body that
// stopped short of its declared length (curl exit 18) was fetched once and the
// short file was never retried, so the harness died at the pinned-digest gate
// with 380,669,235 bytes missing. The fix retries that interrupted transfer a
// bounded number of times into a fresh output file and promotes nothing that
// has not verified against the pin.

// vmImageFetchFixture is one local TLS origin plus the fixture it serves.
type vmImageFetchFixture struct {
	body     []byte
	digest   string
	requests *requestCounter
	server   *httptest.Server
	caFile   string
}

type requestCounter struct {
	mu sync.Mutex
	n  int
}

func (c *requestCounter) bump() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n++
	return c.n
}

func (c *requestCounter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// truncate is the interrupted-body response: it declares the full length, sends
// half of it and ends the handler. net/http cannot complete the declared body,
// so it closes the connection and curl reports exit 18, exactly as it did in the
// failing CI job.
func (f *vmImageFetchFixture) truncate(w http.ResponseWriter) {
	w.Header().Set("Content-Length", strconv.Itoa(len(f.body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(f.body[:len(f.body)/2])

	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

// complete is the second-attempt response: the full body under its declared
// length.
func (f *vmImageFetchFixture) complete(w http.ResponseWriter) {
	w.Header().Set("Content-Length", strconv.Itoa(len(f.body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(f.body)
}

// newVMImageFetchFixture starts a TLS origin and records the server's own
// certificate as the CA bundle curl must trust. The URL the fetched image is
// pinned to is HTTPS, so a plain-HTTP shortcut cannot stand in for it.
func newVMImageFetchFixture(t *testing.T, body []byte, handler func(*vmImageFetchFixture, http.ResponseWriter, *http.Request)) *vmImageFetchFixture {
	t.Helper()

	if _, err := exec.LookPath("curl"); err != nil {
		t.Skipf("skipping: curl is not on PATH (%v)", err)
	}

	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("skipping: bash is not on PATH (%v)", err)
	}

	sum := sha256.Sum256(body)
	fixture := &vmImageFetchFixture{
		body:     body,
		digest:   hex.EncodeToString(sum[:]),
		requests: &requestCounter{},
	}

	fixture.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.requests.bump()
		handler(fixture, w, r)
	}))
	t.Cleanup(fixture.server.Close)

	certificate, err := x509.ParseCertificate(fixture.server.TLS.Certificates[0].Certificate[0])
	require.NoError(t, err)

	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Raw})
	caFile := filepath.Join(t.TempDir(), "origin-ca.pem")
	require.NoError(t, os.WriteFile(caFile, pemBytes, 0o600))
	fixture.caFile = caFile

	return fixture
}

// pinTable writes the single-row pinning table that points fetch_image at the
// local origin. It uses the same inert assignment grammar as test/vm/images.env.
func (f *vmImageFetchFixture) pinTable(t *testing.T, family, digest string) string {
	t.Helper()

	table := filepath.Join(t.TempDir(), "images.env")
	row := strings.ToUpper(family)
	source := fmt.Sprintf(
		"VM_IMAGE_%s_URL=%q\nVM_IMAGE_%s_ALGORITHM=\"sha256\"\nVM_IMAGE_%s_DIGEST=%q\n",
		row, f.server.URL+"/image.qcow2", row, row, digest,
	)
	require.NoError(t, os.WriteFile(table, []byte(source), 0o600))

	return table
}

// runFetchImage sources the real library with bash and calls fetch_image, which
// is the boundary the CI job crosses. The retry delay is zero so the retry tests
// stay fast; every other retry bound is the production default. An empty digest
// means the pin is the fixture's own digest.
func (f *vmImageFetchFixture) runFetchImage(t *testing.T, family, cacheDir string, attempts int, digest string) (string, string, error) {
	t.Helper()

	if digest == "" {
		digest = f.digest
	}

	library, err := filepath.Abs(vmImagesLibPath)
	require.NoError(t, err)

	table := f.pinTable(t, family, digest)

	// shellcheck disable=SC2016
	const drive = `set -euo pipefail
. "$1"
fetch_image "$2" "$3"
`

	cmd := exec.Command("bash", "-c", drive, "vm-image-fetch-test", library, family, cacheDir)
	cmd.Env = append(os.Environ(),
		"VM_IMAGES_ENV="+table,
		"CURL_CA_BUNDLE="+f.caFile,
		"IMAGE_FETCH_ATTEMPTS="+strconv.Itoa(attempts),
		"IMAGE_FETCH_RETRY_DELAY=0",
	)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = cmd.Run()

	return stdout.String(), stderr.String(), err
}

// cacheEntries lists everything left in the cache directory, so a test can
// assert that nothing — no target, no staged partial from any attempt — survives
// a refused download.
func cacheEntries(t *testing.T, cacheDir string) []string {
	t.Helper()

	entries, err := os.ReadDir(cacheDir)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}

	return names
}

// TestVMFetchImageRetriesInterruptedDownload is the #299 regression: the first
// response stops short of its declared length (curl exit 18), the second is
// complete, and fetch_image must retry into a fresh file and return only the
// verified image.
func TestVMFetchImageRetriesInterruptedDownload(t *testing.T) {
	body := bytes.Repeat([]byte("pilothouse-pinned-cloud-image\n"), 4096)
	fixture := newVMImageFetchFixture(t, body, func(f *vmImageFetchFixture, w http.ResponseWriter, _ *http.Request) {
		if f.requests.count() == 1 {
			f.truncate(w)
			return
		}
		f.complete(w)
	})

	cacheDir := filepath.Join(t.TempDir(), "images")
	stdout, stderr, err := fixture.runFetchImage(t, "testfamily", cacheDir, 3, "")
	require.NoErrorf(t, err, "fetch_image must retry an interrupted body; stderr:\n%s", stderr)

	target := filepath.Join(cacheDir, "image.qcow2")
	require.Equalf(t, target+"\n", stdout,
		"fetch_image must print only the verified image path on standard output; stderr:\n%s", stderr)
	require.Equalf(t, 2, fixture.requests.count(),
		"the interrupted first transfer must be retried exactly once when the second succeeds")

	downloaded, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Truef(t, bytes.Equal(body, downloaded),
		"the promoted image must be the complete body: expected %d bytes, got %d", len(body), len(downloaded))

	sum := sha256.Sum256(downloaded)
	require.Equalf(t, fixture.digest, hex.EncodeToString(sum[:]),
		"the promoted image must match the pinned digest")

	require.Equalf(t, []string{"image.qcow2"}, cacheEntries(t, cacheDir),
		"a completed fetch must leave exactly the verified image in the cache: no partial file from any attempt may remain")
}

// TestVMFetchImageNeverPromotesAPermanentlyInterruptedDownload pins the other
// half of the fix: when every attempt is interrupted, the run fails after a
// bounded number of attempts and the cache holds nothing a later run could
// mistake for a usable image.
func TestVMFetchImageNeverPromotesAPermanentlyInterruptedDownload(t *testing.T) {
	body := bytes.Repeat([]byte("interrupted-body\n"), 8192)
	fixture := newVMImageFetchFixture(t, body, func(f *vmImageFetchFixture, w http.ResponseWriter, _ *http.Request) {
		f.truncate(w)
	})

	cacheDir := filepath.Join(t.TempDir(), "images")
	stdout, stderr, err := fixture.runFetchImage(t, "testfamily", cacheDir, 2, "")
	require.Errorf(t, err, "fetch_image must fail when every attempt is interrupted")
	require.Emptyf(t, stdout, "a failed fetch must print nothing on standard output; stderr:\n%s", stderr)
	require.Containsf(t, stderr, "download failed after 2 attempts",
		"the failure must name the exhausted attempt bound; stderr:\n%s", stderr)
	require.Containsf(t, stderr, "curl exit 18",
		"the failure must name the interrupted transfer; stderr:\n%s", stderr)
	require.Equalf(t, 2, fixture.requests.count(),
		"the attempt bound must bound the number of transfers as well")

	require.Emptyf(t, cacheEntries(t, cacheDir),
		"a permanently interrupted download must leave no target and no staged partial behind")
}

// TestVMFetchImageConcurrentFetchesUseDistinctStages pins the review-round-2
// defect: the cache directory is shared between runs, so with a fixed staging
// name two concurrent fetches of the same image share one file. Fetch B could
// remove or overwrite the file fetch A had already verified, and A's rename
// could then promote B's bytes without any digest check. The fix stages every
// transfer in its own mktemp file.
//
// The two fetches are overlapped deterministically, not with sleeps: the first
// request's handler blocks until the second fetch has started and its request
// handler has recorded the cache directory, so both staging files exist and are
// observable at the same instant. With a shared stage the second snapshot holds
// one file, not two; with unique stages each fetch has its own, and neither can
// promote a body the other wrote.
func TestVMFetchImageConcurrentFetchesUseDistinctStages(t *testing.T) {
	body := bytes.Repeat([]byte("concurrent-pinned-cloud-image\n"), 2048)
	cacheDir := filepath.Join(t.TempDir(), "images")

	const fetchers = 2
	const targetName = "image.qcow2"

	var mu sync.Mutex
	snapshots := make([][]string, fetchers)
	entered := []chan struct{}{make(chan struct{}), make(chan struct{})}
	release := make(chan struct{})
	var listErr error

	fixture := newVMImageFetchFixture(t, body, func(f *vmImageFetchFixture, w http.ResponseWriter, _ *http.Request) {
		index := f.requests.count() - 1
		if index < 0 || index >= fetchers {
			f.complete(w)
			return
		}

		entries, err := os.ReadDir(cacheDir)
		if err != nil {
			mu.Lock()
			listErr = err
			mu.Unlock()
		} else {
			stages := make([]string, 0, len(entries))
			for _, entry := range entries {
				if entry.Name() != targetName {
					stages = append(stages, entry.Name())
				}
			}
			mu.Lock()
			snapshots[index] = stages
			mu.Unlock()
		}

		close(entered[index])
		<-release
		f.complete(w)
	})

	// fetch starts one fetch_image process and returns its result channel.
	fetch := func() <-chan error {
		result := make(chan error, 1)
		go func() {
			_, _, err := fixture.runFetchImage(t, "testfamily", cacheDir, 1, "")
			result <- err
		}()
		return result
	}

	first := fetch()
	select {
	case <-entered[0]:
	case <-time.After(30 * time.Second):
		t.Fatal("the first fetch never reached the origin")
	}

	second := fetch()
	select {
	case <-entered[1]:
	case <-time.After(30 * time.Second):
		t.Fatal("the second fetch never reached the origin")
	}

	// Both requests are now parked at the origin with their staging files on
	// disk, so this snapshot comparison is deterministic.
	close(release)

	require.NoError(t, <-first, "the first fetch must promote the verified image")
	require.NoError(t, <-second, "the second fetch must promote the verified image")

	mu.Lock()
	err := listErr
	firstStages, secondStages := snapshots[0], snapshots[1]
	mu.Unlock()

	require.NoError(t, err)
	require.Lenf(t, firstStages, 1,
		"the first in-flight fetch must own exactly one staging file")
	require.Lenf(t, secondStages, 2,
		"two overlapping fetches must not share a staging path (saw %v)", secondStages)
	require.Containsf(t, secondStages, firstStages[0],
		"the first fetch's stage must still exist while the second fetch runs")
	for _, stage := range secondStages {
		require.Truef(t, strings.HasPrefix(stage, ".image-fetch."),
			"staging must use a per-transfer name inside the cache directory, got %q", stage)
	}
	require.NotEqualf(t, secondStages[0], secondStages[1],
		"the two fetches must use distinct staging files, got %v", secondStages)

	target := filepath.Join(cacheDir, targetName)
	downloaded, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Truef(t, bytes.Equal(body, downloaded),
		"the promoted image must be the verified body: expected %d bytes, got %d", len(body), len(downloaded))

	sum := sha256.Sum256(downloaded)
	require.Equalf(t, fixture.digest, hex.EncodeToString(sum[:]),
		"the promoted image must match the pinned digest")
	require.Equalf(t, []string{targetName}, cacheEntries(t, cacheDir),
		"each fetch must clean up only its own stage, leaving the verified image alone")
}

// wrong body into a good one: a complete transfer whose digest does not match
// the pin fails immediately, naming both digests, and is never promoted.
func TestVMFetchImageRejectsACompleteButWrongDigest(t *testing.T) {
	fixture := newVMImageFetchFixture(t, bytes.Repeat([]byte("complete-but-wrong\n"), 4096),
		func(f *vmImageFetchFixture, w http.ResponseWriter, _ *http.Request) {
			f.complete(w)
		})

	const wrongDigest = "0000000000000000000000000000000000000000000000000000000000000000"

	cacheDir := filepath.Join(t.TempDir(), "images")
	stdout, stderr, err := fixture.runFetchImage(t, "testfamily", cacheDir, 2, wrongDigest)
	require.Errorf(t, err, "fetch_image must fail when the complete body does not match the pin")
	require.Emptyf(t, stdout, "a rejected download must print nothing on standard output; stderr:\n%s", stderr)
	require.Containsf(t, stderr, "sha256 mismatch",
		"the failure must identify the mismatch; stderr:\n%s", stderr)
	require.Containsf(t, stderr, "expected "+wrongDigest,
		"the failure must name the expected digest; stderr:\n%s", stderr)
	require.Equalf(t, 1, fixture.requests.count(),
		"a digest mismatch is permanent and must not be retried")

	require.Emptyf(t, cacheEntries(t, cacheDir),
		"a rejected body must leave no target and no staged partial behind")
}

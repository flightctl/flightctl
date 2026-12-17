package nvidia

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"math"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func cmsTestCert(t *testing.T, cn string) (derBytes []byte, fp string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	sum := sha256.Sum256(der)
	return der, hex.EncodeToString(sum[:])
}

func cmsBudgets() BudgetLimits {
	return BudgetLimits{MaxCertificates: 10, MaxAsn1Depth: 20, MaxAsn1Nodes: 100, MaxScratchBytes: 1 << 20}
}

func defaultCmsInput(t *testing.T, scratchDir string, anchorDER []byte) CmsVerifyInput {
	t.Helper()
	return CmsVerifyInput{
		Mode: "edk2-fmp-pkcs7-v1", SignatureDER: []byte{0x30, 0x82, 0x01, 0x00},
		Payload: []byte{0x01, 0x02, 0x03, 0x04}, MonotonicCount: 42,
		AnchorDER: anchorDER, ScratchDir: scratchDir, TimeoutSec: 10, Budgets: cmsBudgets(),
	}
}

func countLE(v uint64) []byte {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], v)
	return buf[:]
}

func simulateSuccess(dir string, payload []byte, count uint64, signerDER []byte) error {
	content := append(append([]byte{}, payload...), countLE(count)...)
	if err := os.WriteFile(filepath.Join(dir, cmsVerifiedFile), content, 0o600); err != nil {
		return err
	}
	signerPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: signerDER})
	return os.WriteFile(filepath.Join(dir, cmsSignerFile), signerPEM, 0o600)
}

// stubExecuter satisfies executer.Executer for same-package tests.
type stubExecuter struct {
	onCommand func(context.Context, string, []string)
}

func (s *stubExecuter) CommandContext(ctx context.Context, command string, args ...string) *exec.Cmd {
	if s.onCommand != nil {
		s.onCommand(ctx, command, args)
	}
	return exec.CommandContext(ctx, command, args...)
}
func (s *stubExecuter) Execute(string, ...string) (string, string, int) { return "", "", 0 }
func (s *stubExecuter) ExecuteWithContext(context.Context, string, ...string) (string, string, int) {
	return "", "", 0
}
func (s *stubExecuter) ExecuteWithContextFromDir(context.Context, string, string, []string, ...string) (string, string, int) {
	return "", "", 0
}
func (s *stubExecuter) ExecuteWithBoundedOutputFromDir(context.Context, string, string, []string, int, ...string) (string, string, int) {
	return "", "", 0
}

func TestVerifyCMS(t *testing.T) {
	anchorDER, anchorFP := cmsTestCert(t, "CMS Anchor")
	signerDER, signerFP := cmsTestCert(t, "CMS Signer")
	payload := []byte{0x01, 0x02, 0x03, 0x04}
	expectedContent := append(append([]byte{}, payload...), countLE(42)...)
	contentDigest := func() string { sum := sha256.Sum256(expectedContent); return hex.EncodeToString(sum[:]) }()

	t.Run("When files are prepared it should use the fixed invocation", func(t *testing.T) {
		input := defaultCmsInput(t, t.TempDir(), anchorDER)
		runCalls := 0
		result, err := verifyCMSInternal(context.Background(), input, &stubExecuter{}, cmsOpts{
			runCmd: func(cmd *exec.Cmd) error {
				runCalls++
				sig, content, anchor := filepath.Join(cmd.Dir, cmsSigFile), filepath.Join(cmd.Dir, cmsContentFile), filepath.Join(cmd.Dir, cmsAnchorFile)
				require.Equal(t, "/usr/bin/openssl", cmd.Path)
				require.Equal(t, []string{"/usr/bin/openssl", "cms", "-verify", "-binary", "-inform", "DER",
					"-in", sig, "-content", content, "-CAfile", anchor, "-no-CApath", "-no-CAstore", "-purpose", "any",
					"-partial_chain", "-no_check_time", "-verify_retcode", "-signer", filepath.Join(cmd.Dir, cmsSignerFile),
					"-out", filepath.Join(cmd.Dir, cmsVerifiedFile)}, cmd.Args)
				require.Equal(t, []string{}, cmd.Env)
				info, err := os.Stat(cmd.Dir)
				require.NoError(t, err)
				require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
				for path, want := range map[string][]byte{
					sig: input.SignatureDER, content: expectedContent,
					anchor: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: anchorDER}),
				} {
					info, err := os.Stat(path)
					require.NoError(t, err)
					require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
					got, err := os.ReadFile(path)
					require.NoError(t, err)
					require.Equal(t, want, got)
				}
				return simulateSuccess(cmd.Dir, input.Payload, input.MonotonicCount, signerDER)
			},
		})
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, 1, runCalls)
		entries, err := os.ReadDir(input.ScratchDir)
		require.NoError(t, err)
		require.Empty(t, entries)
	})

	t.Run("When OpenSSLPath is set it should use the custom binary path", func(t *testing.T) {
		input := defaultCmsInput(t, t.TempDir(), anchorDER)
		input.OpenSSLPath = "/input/verifier/usr/bin/openssl"
		result, err := verifyCMSInternal(context.Background(), input, &stubExecuter{}, cmsOpts{
			runCmd: func(cmd *exec.Cmd) error {
				require.Equal(t, "/input/verifier/usr/bin/openssl", cmd.Path)
				require.Equal(t, "/input/verifier/usr/bin/openssl", cmd.Args[0])
				return simulateSuccess(cmd.Dir, input.Payload, input.MonotonicCount, signerDER)
			},
		})
		require.NoError(t, err)
		require.NotNil(t, result)
		require.True(t, result.Verified)
	})

	t.Run("When openssl succeeds it should return correct fingerprints", func(t *testing.T) {
		scratchDir := t.TempDir()
		input := defaultCmsInput(t, scratchDir, anchorDER)
		result, err := verifyCMSInternal(context.Background(), input, &stubExecuter{}, cmsOpts{
			runCmd: func(cmd *exec.Cmd) error {
				// Find the scratch dir from the process — we need to write files.
				// Use the scratch dir's temp subdirectory.
				entries, _ := os.ReadDir(scratchDir)
				for _, e := range entries {
					d := filepath.Join(scratchDir, e.Name())
					if e.IsDir() {
						return simulateSuccess(d, payload, 42, signerDER)
					}
				}
				return errors.New("no scratch subdir found")
			},
		})
		require.NoError(t, err)
		require.NotNil(t, result)
		require.True(t, result.Verified)
		require.Equal(t, anchorFP, result.AnchorFingerprint)
		require.Equal(t, contentDigest, result.ContentDigest)
		require.Len(t, result.SignerFingerprints, 1)
		require.Equal(t, signerFP, result.SignerFingerprints[0])
	})

	t.Run("When monotonic count has nontrivial LE value it should round-trip exactly", func(t *testing.T) {
		scratchDir := t.TempDir()
		input := defaultCmsInput(t, scratchDir, anchorDER)
		input.MonotonicCount = 0xFEDCBA9876543210
		require.Equal(t, []byte{0x10, 0x32, 0x54, 0x76, 0x98, 0xBA, 0xDC, 0xFE}, countLE(0xFEDCBA9876543210))

		result, err := verifyCMSInternal(context.Background(), input, &stubExecuter{}, cmsOpts{
			runCmd: func(cmd *exec.Cmd) error {
				entries, _ := os.ReadDir(scratchDir)
				for _, e := range entries {
					d := filepath.Join(scratchDir, e.Name())
					if e.IsDir() {
						return simulateSuccess(d, payload, 0xFEDCBA9876543210, signerDER)
					}
				}
				return errors.New("no dir")
			},
		})
		require.NoError(t, err)
		require.NotNil(t, result)
	})

	t.Run("When verified content differs it should reject", func(t *testing.T) {
		input := defaultCmsInput(t, t.TempDir(), anchorDER)
		result, err := verifyCMSInternal(context.Background(), input, &stubExecuter{}, cmsOpts{
			runCmd: func(cmd *exec.Cmd) error {
				return simulateSuccess(cmd.Dir, input.Payload, input.MonotonicCount+1, signerDER)
			},
		})
		var ae *AuthError
		require.ErrorAs(t, err, &ae)
		require.Equal(t, "ArtifactUnauthenticated", ae.Reason)
		require.Nil(t, result)
	})

	t.Run("When context is already canceled it should not launch", func(t *testing.T) {
		scratchDir := t.TempDir()
		input := defaultCmsInput(t, scratchDir, anchorDER)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		runCalled := 0
		result, err := verifyCMSInternal(ctx, input, &stubExecuter{}, cmsOpts{
			runCmd: func(cmd *exec.Cmd) error { runCalled++; return nil },
		})
		require.Error(t, err)
		require.Nil(t, result)
		require.Equal(t, 0, runCalled)
	})

	t.Run("When empty inputs it should reject before launch", func(t *testing.T) {
		scratchDir := t.TempDir()
		for _, tc := range []struct {
			name   string
			mutate func(*CmsVerifyInput)
		}{
			{"empty sig", func(i *CmsVerifyInput) { i.SignatureDER = nil }},
			{"empty payload", func(i *CmsVerifyInput) { i.Payload = nil }},
			{"unsupported mode", func(i *CmsVerifyInput) { i.Mode = "bad" }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				input := defaultCmsInput(t, scratchDir, anchorDER)
				tc.mutate(&input)
				result, err := VerifyCMS(context.Background(), input, &stubExecuter{})
				require.Error(t, err)
				require.Nil(t, result)
			})
		}
	})
}

func TestCmsAnchorValidation(t *testing.T) {
	t.Run("When anchor is not valid X.509 it should reject with TrustPrerequisiteMissing", func(t *testing.T) {
		scratchDir := t.TempDir()
		input := defaultCmsInput(t, scratchDir, []byte{0x30, 0x03, 0x01, 0x01, 0xFF}) // valid DER but not a cert
		result, err := VerifyCMS(context.Background(), input, &stubExecuter{})
		require.Error(t, err)
		require.Nil(t, result)
		var ae *AuthError
		require.True(t, errors.As(err, &ae))
		require.Equal(t, "TrustPrerequisiteMissing", ae.Reason)
	})

	t.Run("When anchor is empty it should reject", func(t *testing.T) {
		scratchDir := t.TempDir()
		input := defaultCmsInput(t, scratchDir, nil)
		input.AnchorDER = nil
		result, err := VerifyCMS(context.Background(), input, &stubExecuter{})
		require.Error(t, err)
		require.Nil(t, result)
	})
}

func TestCmsScratchBudget(t *testing.T) {
	anchorDER, _ := cmsTestCert(t, "Budget Anchor")

	input := defaultCmsInput(t, t.TempDir(), anchorDER)
	signerDER, signerFP := cmsTestCert(t, "Budget Signer")
	anchorPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: anchorDER})
	signerPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: signerDER})
	fileCharge := len(input.SignatureDER) + 2*(len(input.Payload)+8) + len(anchorPEM)
	signerCharge := 2*len(signerPEM) + len(signerDER) + 2*sha256.Size + int(reflect.TypeOf("").Size())
	t.Run("Preflight one byte below never parses the anchor", func(t *testing.T) {
		input := input
		input.Budgets.MaxScratchBytes = int64(fileCharge - 1)
		parseCalls, runCalls := 0, 0
		result, err := verifyCMSInternal(context.Background(), input, &stubExecuter{}, cmsOpts{
			parseCert: func(raw []byte) (*x509.Certificate, error) { parseCalls++; return x509.ParseCertificate(raw) },
			runCmd:    func(cmd *exec.Cmd) error { runCalls++; return nil },
		})
		assertCMSBudget(t, err, "maxScratchBytes")
		require.Nil(t, result)
		require.Zero(t, parseCalls)
		require.Zero(t, runCalls)
		entries, err := os.ReadDir(input.ScratchDir)
		require.NoError(t, err)
		require.Empty(t, entries)
	})

	for _, tc := range []struct {
		name      string
		remainder int
		wantOK    bool
	}{
		{"Signer file fits full cap but not file remainder", len(signerPEM) - 1, false},
		{"Managed allocation one byte below", signerCharge - 1, false},
		{"Exact managed allowance", signerCharge, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := input
			input.Budgets.MaxScratchBytes = int64(fileCharge + tc.remainder)
			parseCalls := 0
			result, err := verifyCMSInternal(context.Background(), input, &stubExecuter{}, cmsOpts{
				parseCert: func(raw []byte) (*x509.Certificate, error) { parseCalls++; return x509.ParseCertificate(raw) },
				runCmd: func(cmd *exec.Cmd) error {
					return simulateSuccess(cmd.Dir, input.Payload, input.MonotonicCount, signerDER)
				},
			})
			if !tc.wantOK {
				assertCMSBudget(t, err, "maxScratchBytes")
				require.Nil(t, result)
				require.Equal(t, 1, parseCalls, "only the approved anchor may have been parsed")
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{signerFP}, result.SignerFingerprints)
			require.Equal(t, 2, parseCalls)
		})
	}

	t.Run("When budgets are non-positive it should reject", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(*CmsVerifyInput)
		}{
			{"zero scratch", func(i *CmsVerifyInput) { i.Budgets.MaxScratchBytes = 0 }},
			{"zero certs", func(i *CmsVerifyInput) { i.Budgets.MaxCertificates = 0 }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				scratchDir := t.TempDir()
				input := defaultCmsInput(t, scratchDir, anchorDER)
				tc.mutate(&input)
				result, err := VerifyCMS(context.Background(), input, &stubExecuter{})
				require.Error(t, err)
				require.Nil(t, result)
			})
		}
	})
}

func assertCMSBudget(t *testing.T, err error, key string) {
	t.Helper()
	var auth *AuthError
	require.ErrorAs(t, err, &auth)
	require.Equal(t, "ResourceLimitExceeded", auth.Reason)
	require.Equal(t, key, auth.ExceededBudget)
}

func TestCmsSignerOutputValidation(t *testing.T) {
	der, fp := cmsTestCert(t, "Signer")
	valid := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	otherDER, otherFP := cmsTestCert(t, "Other signer")
	other := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: otherDER})
	badDER := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der[:len(der)-1]})
	trailingDER := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: append(bytes.Clone(der), 0)})
	write := func(t *testing.T, data []byte) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), cmsSignerFile)
		require.NoError(t, os.WriteFile(path, data, 0o600))
		return path
	}
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"non-certificate block", pem.EncodeToMemory(&pem.Block{Type: "STANDALONE DATA", Bytes: der})},
		{"trailing data after complete PEM", append(bytes.Clone(valid), []byte("trailing data")...)},
		{"truncated certificate", badDER},
		{"trailing DER byte", trailingDER},
		{"invalid first certificate followed by valid", append(bytes.Clone(badDER), valid...)},
		{"truncated PEM framing", valid[:len(valid)-6]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limits := cmsBudgets()
			calls := 0
			result, err := parseStrictSignerCerts(context.Background(), write(t, tc.data), limits.MaxScratchBytes, limits,
				func(raw []byte) (*x509.Certificate, error) { calls++; return x509.ParseCertificate(raw) })
			var ae *AuthError
			require.ErrorAs(t, err, &ae)
			require.Equal(t, "ArtifactUnauthenticated", ae.Reason)
			require.Nil(t, result)
			require.Zero(t, calls)
		})
	}
	t.Run("Consumes every complete certificate in order", func(t *testing.T) {
		limits := cmsBudgets()
		path := write(t, append(bytes.Clone(valid), other...))
		result, err := parseStrictSignerCerts(context.Background(), path, limits.MaxScratchBytes, limits, x509.ParseCertificate)
		require.NoError(t, err)
		require.Equal(t, []string{fp, otherFP}, result)
		limits.MaxCertificates = 1
		calls := 0
		result, err = parseStrictSignerCerts(context.Background(), path, limits.MaxScratchBytes, limits,
			func(raw []byte) (*x509.Certificate, error) { calls++; return x509.ParseCertificate(raw) })
		assertCMSBudget(t, err, "maxCertificates")
		require.Nil(t, result)
		require.Zero(t, calls)
	})
	depth, nodes := fixtureDERStats(t, der, 1)
	for _, tc := range []struct {
		key    string
		exact  int64
		update func(*BudgetLimits, int64)
	}{
		{"maxAsn1Depth", depth, func(l *BudgetLimits, n int64) { l.MaxAsn1Depth = n }},
		{"maxAsn1Nodes", nodes, func(l *BudgetLimits, n int64) { l.MaxAsn1Nodes = n }},
	} {
		t.Run(tc.key, func(t *testing.T) {
			limits := cmsBudgets()
			path := write(t, valid)
			calls := 0
			parse := func(raw []byte) (*x509.Certificate, error) {
				calls++
				require.Equal(t, der, raw)
				return x509.ParseCertificate(raw)
			}
			tc.update(&limits, tc.exact-1)
			result, err := parseStrictSignerCerts(context.Background(), path, limits.MaxScratchBytes, limits, parse)
			assertCMSBudget(t, err, tc.key)
			require.Zero(t, calls)
			require.Nil(t, result)
			tc.update(&limits, tc.exact)
			result, err = parseStrictSignerCerts(context.Background(), path, limits.MaxScratchBytes, limits, parse)
			require.NoError(t, err)
			require.Equal(t, []string{fp}, result)
			require.Equal(t, 1, calls)
		})
	}
}

func TestCmsDeadline(t *testing.T) {
	anchorDER, _ := cmsTestCert(t, "Deadline Anchor")
	signerDER, _ := cmsTestCert(t, "Deadline Signer")
	t.Run("Earlier parent deadline reaches verifier and cleanup follows timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			input := defaultCmsInput(t, t.TempDir(), anchorDER)
			deadline := time.Now().Add(100 * time.Millisecond)
			parent, cancel := context.WithDeadline(context.Background(), deadline)
			defer cancel()
			var observed context.Context
			cmdExec := &stubExecuter{onCommand: func(ctx context.Context, _ string, _ []string) {
				observed = ctx
				got, ok := ctx.Deadline()
				require.True(t, ok)
				require.Equal(t, deadline, got)
			}}
			var launchedDir, cleanedDir string
			result, err := verifyCMSInternal(parent, input, cmdExec, cmsOpts{
				runCmd: func(cmd *exec.Cmd) error {
					launchedDir = cmd.Dir
					require.NotNil(t, observed)
					select {
					case <-observed.Done():
						require.ErrorIs(t, observed.Err(), context.DeadlineExceeded)
					case <-time.After(2 * time.Second):
						t.Fatal("command context did not expire")
					}
					return observed.Err()
				},
				cleanupFn: func(path string) error { cleanedDir = path; return os.RemoveAll(path) },
			})
			assertCMSBudget(t, err, "opensslTimeoutSeconds")
			require.Nil(t, result)
			require.NotEmpty(t, launchedDir)
			require.Equal(t, launchedDir, cleanedDir)
			_, err = os.Stat(launchedDir)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	})

	for _, tc := range []struct {
		name   string
		prep   time.Duration
		launch bool
	}{
		{"Uses entry deadline after slower preparation", 2 * time.Second, true},
		{"Preparation uses up deadline before command construction", 6 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				input := defaultCmsInput(t, t.TempDir(), anchorDER)
				input.TimeoutSec = 5
				entry := time.Now()
				var commands, prepCalls int
				cmdExec := &stubExecuter{onCommand: func(ctx context.Context, _ string, _ []string) {
					commands++
					require.True(t, tc.launch)
					deadline, ok := ctx.Deadline()
					require.True(t, ok)
					require.Equal(t, entry.Add(5*time.Second), deadline)
					require.Equal(t, 5*time.Second-tc.prep, time.Until(deadline))
				}}
				result, err := verifyCMSInternal(context.Background(), input, cmdExec, cmsOpts{
					parseCert: func(raw []byte) (*x509.Certificate, error) {
						if bytes.Equal(raw, anchorDER) {
							prepCalls++
							time.Sleep(tc.prep)
						}
						return x509.ParseCertificate(raw)
					},
					runCmd: func(cmd *exec.Cmd) error {
						return simulateSuccess(cmd.Dir, input.Payload, input.MonotonicCount, signerDER)
					},
				})
				require.Equal(t, 1, prepCalls)
				if tc.launch {
					require.NoError(t, err)
					require.True(t, result.Verified)
					require.Equal(t, 1, commands)
				} else {
					assertCMSBudget(t, err, "opensslTimeoutSeconds")
					require.Nil(t, result)
					require.Zero(t, commands)
				}
			})
		})
	}
}

func TestCmsCleanup(t *testing.T) {
	anchor, _ := cmsTestCert(t, "Cleanup Anchor")
	signer, _ := cmsTestCert(t, "Cleanup Signer")
	for _, tc := range []struct {
		name                      string
		verifyFails, cleanupFails bool
	}{
		{"Failed cleanup prevents otherwise successful result", false, true},
		{"Preserves verification failure and sanitized cleanup failure", true, true},
		{"Clean exit removes private work directory", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := defaultCmsInput(t, t.TempDir(), anchor)
			var callDir, cleanupDir string
			cleanups := 0
			result, err := verifyCMSInternal(context.Background(), input, &stubExecuter{}, cmsOpts{
				runCmd: func(cmd *exec.Cmd) error {
					callDir = cmd.Dir
					if tc.verifyFails {
						return errors.New("local simulated verifier failure")
					}
					return simulateSuccess(cmd.Dir, input.Payload, input.MonotonicCount, signer)
				},
				cleanupFn: func(path string) error {
					cleanupDir = path
					cleanups++
					if tc.cleanupFails {
						return &os.PathError{Op: "remove", Path: path, Err: os.ErrPermission}
					}
					return os.RemoveAll(path)
				},
			})
			require.NotEmpty(t, callDir)
			require.Equal(t, callDir, cleanupDir)
			require.Equal(t, 1, cleanups)
			if tc.cleanupFails {
				var ae *AuthError
				require.ErrorAs(t, err, &ae)
				require.Equal(t, "ArtifactUnauthenticated", ae.Reason)
				require.Nil(t, result)
				require.ErrorContains(t, err, "scratch cleanup failed")
				require.NotContains(t, err.Error(), callDir)
				if tc.verifyFails {
					require.ErrorContains(t, err, "CMS signature verification failed")
				}
				require.DirExists(t, callDir)
				return
			}
			require.NoError(t, err)
			require.True(t, result.Verified)
			_, err = os.Stat(callDir)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func TestComputePEMLen(t *testing.T) {
	require.Equal(t, int64(-1), computePEMLen(math.MaxInt64))
	t.Run("When DER is known size it should match actual PEM encoding length", func(t *testing.T) {
		// Generate a cert and compare computed vs actual PEM length.
		derBytes, _ := cmsTestCert(t, "PEM Len")
		actual := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})
		computed := computePEMLen(int64(len(derBytes)))
		require.Equal(t, int64(len(actual)), computed,
			"computed PEM length %d != actual %d for DER of %d bytes", computed, len(actual), len(derBytes))
	})

	t.Run("When DER is small it should still compute correctly", func(t *testing.T) {
		small := []byte{0x30, 0x03, 0x01, 0x01, 0xFF}
		actual := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: small})
		computed := computePEMLen(int64(len(small)))
		require.Equal(t, int64(len(actual)), computed)
	})
}

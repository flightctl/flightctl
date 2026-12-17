package nvidia

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/flightctl/flightctl/pkg/executer"
)

// CMS verification wrapper for detached PKCS#7/CMS signatures.

const opensslBinaryPath = "/usr/bin/openssl"
const supportedCmsMode = "edk2-fmp-pkcs7-v1"

const (
	cmsSigFile      = "sig.der"
	cmsContentFile  = "content.bin"
	cmsAnchorFile   = "anchor.pem"
	cmsSignerFile   = "signer.pem"
	cmsVerifiedFile = "verified.bin"
)

// PEM framing constants from encoding/pem.
const (
	pemCertBegin = "-----BEGIN CERTIFICATE-----"
	pemCertEnd   = "-----END CERTIFICATE-----"
)

// CmsVerifyInput carries the inputs for a single CMS verification call.
type CmsVerifyInput struct {
	Mode           string
	SignatureDER   []byte
	Payload        []byte
	MonotonicCount uint64
	AnchorDER      []byte
	ScratchDir     string
	TimeoutSec     int64
	Budgets        BudgetLimits
	// OpenSSLPath overrides the default /usr/bin/openssl binary path.
	// When empty, the default opensslBinaryPath is used. The launcher
	// stages the qualified verifier at /input/verifier/usr/bin/openssl
	// and must set this to use the admitted bytes, not a host fallback.
	OpenSSLPath string
	// OpenSSLFile, when set, is a descriptor-backed sealed copy of the
	// admitted verifier binary. The child process inherits this descriptor
	// via ExtraFiles and execs via /proc/self/fd/N, eliminating any TOCTOU
	// between observation and execution. Takes precedence over OpenSSLPath.
	OpenSSLFile *os.File
}

// CmsResult is the outcome of one OpenSSL CMS verification invocation.
type CmsResult struct {
	Verified           bool
	AnchorFingerprint  string
	SignerFingerprints []string
	ContentDigest      string
}

// cmsOpts holds private per-call injectable seams for deterministic tests.
type cmsOpts struct {
	runCmd    func(cmd *exec.Cmd) error // nil uses the real command lifecycle
	parseCert func([]byte) (*x509.Certificate, error)
	nowFunc   func() time.Time
	cleanupFn func(string) error
}

// VerifyCMS runs the fixed OpenSSL CMS invocation for the supported mode.
func VerifyCMS(ctx context.Context, input CmsVerifyInput, cmdExec executer.Executer) (*CmsResult, error) {
	return verifyCMSInternal(ctx, input, cmdExec, cmsOpts{})
}

func verifyCMSInternal(ctx context.Context, input CmsVerifyInput, cmdExec executer.Executer, opts cmsOpts) (result *CmsResult, retErr error) {
	if opts.parseCert == nil {
		opts.parseCert = x509.ParseCertificate
	}
	if opts.cleanupFn == nil {
		opts.cleanupFn = os.RemoveAll
	}
	now := time.Now
	if opts.nowFunc != nil {
		now = opts.nowFunc
	}

	if err := validateCMSInput(input); err != nil {
		return nil, err
	}

	opCtx, opCancel := cmsMakeDeadline(ctx, now(), input.TimeoutSec)
	defer opCancel()

	if err := opCtx.Err(); err != nil {
		return nil, classifyContextError(err)
	}

	contentLen, signerRemaining, err := cmsPreflight(input)
	if err != nil {
		return nil, err
	}

	anchorCert, err := parseCMSCertificate(input.AnchorDER, input.Budgets, opts.parseCert)
	if err != nil {
		if IsBudgetError(err) {
			return nil, err
		}
		return nil, trustPrereqError("anchor is not one complete X.509 certificate")
	}

	if err := opCtx.Err(); err != nil {
		return nil, classifyContextError(err)
	}

	return cmsExecuteAndVerify(opCtx, input, cmdExec, opts, anchorCert, contentLen, signerRemaining)
}

// validateCMSInput checks all prerequisites before any resource allocation.
func validateCMSInput(input CmsVerifyInput) error {
	if input.Mode != supportedCmsMode {
		return authError("unsupported CMS verification mode")
	}
	if len(input.SignatureDER) == 0 {
		return authError("empty signature DER")
	}
	if len(input.Payload) == 0 {
		return authError("empty payload")
	}
	if len(input.AnchorDER) == 0 {
		return trustPrereqError("empty anchor certificate")
	}
	if input.ScratchDir == "" {
		return authError("empty scratch directory")
	}
	if input.TimeoutSec <= 0 {
		return authError("non-positive timeout")
	}
	if input.TimeoutSec > math.MaxInt64/int64(time.Second) {
		return authError("timeout overflow")
	}
	if input.Budgets.MaxScratchBytes <= 0 {
		return authError("non-positive scratch budget")
	}
	if input.Budgets.MaxCertificates <= 0 || input.Budgets.MaxAsn1Nodes <= 0 || input.Budgets.MaxAsn1Depth <= 0 {
		return authError("non-positive certificate limits")
	}
	return nil
}

// cmsMakeDeadline creates the single absolute operation deadline, clipped
// to the parent context deadline if earlier.
func cmsMakeDeadline(parent context.Context, entryTime time.Time, timeoutSec int64) (context.Context, context.CancelFunc) {
	localTimeout := time.Duration(timeoutSec) * time.Second
	opDeadline := entryTime.Add(localTimeout)
	if parentDeadline, ok := parent.Deadline(); ok && parentDeadline.Before(opDeadline) {
		opDeadline = parentDeadline
	}
	return context.WithDeadline(parent, opDeadline)
}

// cmsPreflight reserves all known file sizes and returns the content
// length and remaining signer budget. Fails before any allocation.
func cmsPreflight(input CmsVerifyInput) (contentLen, signerRemaining int64, err error) {
	contentLen = int64(len(input.Payload))
	if !addCheckedI64(&contentLen, 8) {
		return 0, 0, budgetError("maxScratchBytes", "content length overflow")
	}
	var reserved int64
	if !addCheckedI64(&reserved, int64(len(input.SignatureDER))) ||
		!addCheckedI64(&reserved, contentLen) ||
		!addCheckedI64(&reserved, computePEMLen(int64(len(input.AnchorDER)))) ||
		!addCheckedI64(&reserved, contentLen) || reserved > input.Budgets.MaxScratchBytes {
		return 0, 0, budgetError("maxScratchBytes", "CMS files exceed scratch budget")
	}
	return contentLen, input.Budgets.MaxScratchBytes - reserved, nil
}

// cmsExecuteAndVerify creates the scratch directory, writes files, runs
// the fixed OpenSSL command, and verifies outputs.
func cmsExecuteAndVerify(opCtx context.Context, input CmsVerifyInput,
	cmdExec executer.Executer, opts cmsOpts, anchorCert *x509.Certificate,
	contentLen, signerRemaining int64) (result *CmsResult, retErr error) {

	callDir, err := os.MkdirTemp(input.ScratchDir, "cms-verify-*")
	if err != nil {
		return nil, authError("cannot create scratch directory")
	}
	defer func() {
		cleanErr := opts.cleanupFn(callDir)
		if retErr == nil && opCtx.Err() != nil {
			retErr = classifyContextError(opCtx.Err())
		}
		if cleanErr != nil {
			cleanupErr := authError("scratch cleanup failed")
			if retErr == nil {
				retErr = cleanupErr
			} else {
				retErr = errors.Join(retErr, cleanupErr)
			}
		}
		if retErr != nil {
			result = nil
		}
	}()
	if err := os.Chmod(callDir, 0o700); err != nil {
		return nil, authError("cannot set scratch directory permissions")
	}

	sigPath := filepath.Join(callDir, cmsSigFile)
	contentPath := filepath.Join(callDir, cmsContentFile)
	anchorPath := filepath.Join(callDir, cmsAnchorFile)
	signerPath := filepath.Join(callDir, cmsSignerFile)
	verifiedPath := filepath.Join(callDir, cmsVerifiedFile)

	if err := writeFileExcl(sigPath, input.SignatureDER); err != nil {
		return nil, authError("cannot write signature file")
	}
	if err := writeContentFile(contentPath, input.Payload, input.MonotonicCount); err != nil {
		return nil, authError("cannot write content file")
	}
	if err := writeCMSAnchorFile(anchorPath, anchorCert.Raw); err != nil {
		return nil, authError("cannot write anchor file")
	}

	if err := opCtx.Err(); err != nil {
		return nil, classifyContextError(err)
	}

	if err := cmsRunCommand(opCtx, input, cmdExec, opts, callDir, sigPath, contentPath, anchorPath, signerPath, verifiedPath); err != nil {
		return nil, err
	}

	return cmsVerifyOutputs(opCtx, input, opts, anchorCert, contentLen, signerRemaining, signerPath, verifiedPath)
}

// cmsRunCommand constructs and runs the fixed OpenSSL invocation.
// The binary path is taken from input.OpenSSLPath when set, otherwise
// falls back to the default /usr/bin/openssl. Authenticated operations
// must set OpenSSLPath to the staged verifier binary so the child uses
// the admitted bytes, not a host fallback.
func cmsRunCommand(opCtx context.Context, input CmsVerifyInput, cmdExec executer.Executer, opts cmsOpts,
	callDir, sigPath, contentPath, anchorPath, signerPath, verifiedPath string) error {

	binaryPath := opensslBinaryPath
	var extraFiles []*os.File
	if input.OpenSSLFile != nil {
		// Descriptor-backed exec: the sealed verified binary is inherited
		// by the child via ExtraFiles and exec'd via /proc/self/fd/3.
		binaryPath = "/proc/self/fd/3"
		extraFiles = []*os.File{input.OpenSSLFile}
	} else if input.OpenSSLPath != "" {
		binaryPath = input.OpenSSLPath
	}

	args := []string{
		"cms", "-verify", "-binary",
		"-inform", "DER",
		"-in", sigPath,
		"-content", contentPath,
		"-CAfile", anchorPath,
		"-no-CApath", "-no-CAstore",
		"-purpose", "any",
		"-partial_chain",
		"-no_check_time",
		"-verify_retcode",
		"-signer", signerPath,
		"-out", verifiedPath,
	}

	cmd := cmdExec.CommandContext(opCtx, binaryPath, args...)
	cmd.Dir = callDir
	cmd.Env = []string{}
	cmd.Stdout = nil
	cmd.Stderr = nil
	if len(extraFiles) > 0 {
		cmd.ExtraFiles = extraFiles
	}

	run := opts.runCmd
	if run == nil {
		run = (*exec.Cmd).Run
	}
	runErr := run(cmd)
	if err := opCtx.Err(); err != nil {
		return classifyContextError(err)
	}
	if runErr != nil {
		return authError("CMS signature verification failed")
	}
	return nil
}

// cmsVerifyOutputs reads verified content and signer certs from the
// command's output files.
func cmsVerifyOutputs(opCtx context.Context, input CmsVerifyInput, opts cmsOpts,
	anchorCert *x509.Certificate, contentLen, signerRemaining int64,
	signerPath, verifiedPath string) (*CmsResult, error) {

	if err := opCtx.Err(); err != nil {
		return nil, classifyContextError(err)
	}

	vf, err := openRegularFile(verifiedPath)
	if err != nil {
		return nil, authError("cannot open verified output")
	}
	defer vf.Close()
	vInfo, err := vf.Stat()
	if err != nil || !vInfo.Mode().IsRegular() || vInfo.Size() != contentLen {
		return nil, authError("verified output size or type mismatch")
	}

	if err := compareContent(opCtx, vf, input.Payload, input.MonotonicCount, contentLen); err != nil {
		if ctxErr := opCtx.Err(); ctxErr != nil {
			return nil, classifyContextError(ctxErr)
		}
		return nil, authError("verified output does not match constructed content")
	}
	if info, err := vf.Stat(); err != nil || info.Size() != contentLen || !info.ModTime().Equal(vInfo.ModTime()) {
		return nil, authError("verified output changed during read")
	}

	contentDigest := sha256HexCMS(input.Payload, input.MonotonicCount)
	anchorFP := sha256HexBytes(anchorCert.Raw)

	signerFPs, err := parseStrictSignerCerts(opCtx, signerPath, signerRemaining, input.Budgets, opts.parseCert)
	if err != nil {
		return nil, err
	}

	return &CmsResult{
		Verified:           true,
		AnchorFingerprint:  anchorFP,
		SignerFingerprints: signerFPs,
		ContentDigest:      contentDigest,
	}, nil
}

// computePEMLen returns the exact length of a non-empty CERTIFICATE from
// encoding/pem's 64-column writer, or -1 if the size cannot be represented.
func computePEMLen(derLen int64) int64 {
	if derLen <= 0 {
		return -1
	}
	groups := derLen / 3
	if derLen%3 != 0 {
		groups++
	}
	if groups > math.MaxInt64/4 {
		return -1
	}
	encoded := groups * 4
	lines := encoded / 64
	if encoded%64 != 0 {
		lines++
	}
	total := int64(len(pemCertBegin) + len(pemCertEnd) + 2)
	if !addCheckedI64(&total, encoded) || !addCheckedI64(&total, lines) {
		return -1
	}
	return total
}

func writeCMSAnchorFile(path string, der []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	writeErr := pem.Encode(f, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	return errors.Join(writeErr, f.Close())
}

// writeContentFile writes payload + 8-byte LE count without a second allocation.
func writeContentFile(path string, payload []byte, count uint64) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(payload); err != nil {
		f.Close()
		return err
	}
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], count)
	if _, err := f.Write(buf[:]); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// writeFileExcl writes data to a new file with mode 0600.
func writeFileExcl(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Open output only after the verifier has exited from the private, owned
// directory. Check the path before opening, and verify the same file afterward.
func openRegularFile(path string) (*os.File, error) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() {
		return nil, authError("output is not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) {
		f.Close()
		return nil, authError("output file changed before admission")
	}
	return f, nil
}

// compareContent compares verified output against payload+count using bounded chunks.
func compareContent(ctx context.Context, vf *os.File, payload []byte, count uint64, totalLen int64) error {
	var countBuf [8]byte
	binary.LittleEndian.PutUint64(countBuf[:], count)
	const chunkSize = 4096
	var buf [chunkSize]byte
	payloadLen := int64(len(payload))
	var off int64
	for off < totalLen {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := int64(chunkSize)
		if remain := totalLen - off; remain < n {
			n = remain
		}
		rn, err := vf.ReadAt(buf[:n], off)
		if err != nil && err != io.EOF {
			return err
		}
		if int64(rn) != n {
			return fmt.Errorf("short read at %d", off)
		}
		for i := 0; i < rn; i++ {
			pos := off + int64(i)
			var exp byte
			if pos < payloadLen {
				exp = payload[pos]
			} else {
				exp = countBuf[pos-payloadLen]
			}
			if buf[i] != exp {
				return fmt.Errorf("mismatch at %d", pos)
			}
		}
		off += int64(rn)
	}
	return nil
}

// parseStrictSignerCerts admits the entire output before parsing any certificate.
func parseStrictSignerCerts(ctx context.Context, path string, remaining int64, limits BudgetLimits,
	parseCert func([]byte) (*x509.Certificate, error)) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, classifyContextError(err)
	}
	f, err := openRegularFile(path)
	if err != nil {
		return nil, authError("cannot open signer output")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, authError("cannot stat signer output")
	}
	extent := info.Size()
	if extent <= 0 {
		return nil, authError("no signer certificates in verification output")
	}
	// Reserve the file and its read buffer under one caller-provided remainder.
	if extent > remaining/2 || extent > int64(math.MaxInt) {
		return nil, budgetError("maxScratchBytes", "signer file and read buffer exceed remaining scratch")
	}
	remaining -= 2 * extent
	data := make([]byte, int(extent))
	for off := 0; off < len(data); {
		if err := ctx.Err(); err != nil {
			return nil, classifyContextError(err)
		}
		n := min(4096, len(data)-off)
		if _, err := io.ReadFull(f, data[off:off+n]); err != nil {
			return nil, authError("cannot read complete signer output")
		}
		off += n
	}
	if after, err := f.Stat(); err != nil || after.Size() != extent || !after.ModTime().Equal(info.ModTime()) {
		return nil, authError("signer output changed during read")
	}
	count, maxDER, err := walkCMSSignerPEM(ctx, data, limits.MaxCertificates, nil, nil)
	if err != nil {
		return nil, err
	}
	// One reusable DER buffer and a fixed-size result for the admitted count.
	// Per-certificate X.509 work is separately subject to DER limits and the
	// runner's memory limit; those library internals are not adapter buffers.
	if int64(maxDER) > remaining || int64(count) > (remaining-int64(maxDER))/fingerprintScratchBytes {
		return nil, budgetError("maxScratchBytes", "signer certificate storage exceeds remaining scratch")
	}
	scratch := make([]byte, maxDER)
	fingerprints := make([]string, count)
	_, _, err = walkCMSSignerPEM(ctx, data, limits.MaxCertificates, scratch, func(i int, raw []byte) error {
		cert, err := parseCMSCertificate(raw, limits, parseCert)
		if err != nil {
			return err
		}
		fingerprints[i] = sha256HexBytes(cert.Raw)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return fingerprints, nil
}

// walkCMSSignerPEM consumes the bounded file from its current position. The
// first pass admits framing, count and exact DER lengths with fixed scratch;
// the optional second pass decodes one admitted certificate at a time.
func walkCMSSignerPEM(ctx context.Context, data []byte, certLimit int64, scratch []byte,
	visit func(int, []byte) error) (count, maxDER int, err error) {
	const beginLine = pemCertBegin + "\n"
	decoder := base64.StdEncoding.Strict()
	for {
		// Consume only ordinary separator whitespace, checking the deadline
		// even when the supplied file has no certificate at this position.
		for i := 0; len(data) > 0 && isWSByte(data[0]); i++ {
			if i%4096 == 0 && ctx.Err() != nil {
				return 0, 0, classifyContextError(ctx.Err())
			}
			data = data[1:]
		}
		if len(data) == 0 {
			break
		}
		if err := ctx.Err(); err != nil {
			return 0, 0, classifyContextError(err)
		}
		if !bytes.HasPrefix(data, []byte(beginLine)) {
			return 0, 0, authError("unexpected data in signer output")
		}
		if int64(count) >= certLimit {
			return 0, 0, budgetError("maxCertificates", "signer certificate count exceeds budget")
		}
		data = data[len(beginLine):]
		size := 0
		canContinue := true
		for {
			if err := ctx.Err(); err != nil {
				return 0, 0, classifyContextError(err)
			}
			// Every emitted body line holds at most 64 characters; never
			// search forward for a different block or an arbitrarily long line.
			line, _, complete := bytes.Cut(data[:min(len(data), 65)], []byte{'\n'})
			if !complete {
				return 0, 0, authError("incomplete line in signer certificate")
			}
			data = data[len(line)+1:]
			if string(line) == pemCertEnd {
				break
			}
			if !canContinue || len(line) == 0 || len(line)%4 != 0 || bytes.IndexByte(line, '\r') >= 0 {
				return 0, 0, authError("invalid signer certificate encoding")
			}
			var decoded [48]byte
			n, err := decoder.Decode(decoded[:], line)
			if err != nil {
				return 0, 0, authError("invalid signer certificate encoding")
			}
			if visit != nil {
				if size > len(scratch)-n {
					return 0, 0, budgetError("maxScratchBytes", "signer DER exceeds admitted capacity")
				}
				copy(scratch[size:size+n], decoded[:n])
			}
			size += n // Base64 expansion guarantees decoded bytes do not exceed input length.
			canContinue = len(line) == 64 && n == len(decoded)
		}
		if size == 0 {
			return 0, 0, authError("empty signer certificate")
		}
		if visit != nil {
			if err := visit(count, scratch[:size]); err != nil {
				return 0, 0, err
			}
		}
		count++
		maxDER = max(maxDER, size)
	}
	if count == 0 {
		return 0, 0, authError("no signer certificates in verification output")
	}
	return count, maxDER, nil
}

func parseCMSCertificate(raw []byte, limits BudgetLimits, parseCert func([]byte) (*x509.Certificate, error)) (*x509.Certificate, error) {
	if len(raw) == 0 {
		return nil, authError("empty certificate DER")
	}
	if err := admitDER(raw, limits); err != nil {
		return nil, err
	}
	var root asn1.RawValue
	tail, err := asn1.Unmarshal(raw, &root)
	if err != nil || len(tail) != 0 || !isUniversal(root, asn1.TagSequence, true) {
		return nil, authError("certificate is not one complete DER sequence")
	}
	cert, err := parseCert(raw)
	if err != nil || cert == nil || !bytes.Equal(cert.Raw, raw) {
		return nil, authError("invalid X.509 certificate")
	}
	return cert, nil
}

func isWSByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func classifyContextError(err error) *AuthError {
	if errors.Is(err, context.DeadlineExceeded) {
		return budgetError("opensslTimeoutSeconds", "deadline exceeded")
	}
	return authError("context canceled")
}

func trustPrereqError(msg string) *AuthError {
	return &AuthError{Reason: "TrustPrerequisiteMissing", Message: msg}
}

func sha256HexCMS(payload []byte, count uint64) string {
	h := sha256.New()
	h.Write(payload)
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], count)
	h.Write(buf[:])
	return hex.EncodeToString(h.Sum(nil))
}

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func addCheckedI64(sum *int64, v int64) bool {
	if v < 0 || *sum > math.MaxInt64-v {
		return false
	}
	*sum += v
	return true
}

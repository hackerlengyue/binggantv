package player

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func propRandHex(rng *rand.Rand, numBytes int) string {
	buf := make([]byte, numBytes)
	for i := range buf {
		buf[i] = byte(rng.UintN(256))
	}
	return hex.EncodeToString(buf)
}

func propRandNonce(rng *rand.Rand) string {
	return ffmpegHLSNoncePrefix + propRandHex(rng, 16)
}

func propRandDirID(rng *rand.Rand) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789:_-./"
	n := 1 + rng.IntN(48)
	var b strings.Builder
	b.Grow(n)
	for range n {
		b.WriteByte(alphabet[rng.IntN(len(alphabet))])
	}
	return b.String()
}

func propRandLockState(rng *rand.Rand) hlsLockState {
	st := hlsLockState{
		valid: true,
		nonce: propRandNonce(rng),
	}
	if rng.IntN(2) == 0 {
		st.stageTok = propRandHex(rng, 16)
	}
	if rng.IntN(2) == 0 {
		st.dirID = propRandDirID(rng)
	}
	if rng.IntN(2) == 0 {
		st.finalizing = propRandDirID(rng)
	}
	return st
}

func writeTruncatedFile(t *testing.T, f *os.File, data []byte) {
	t.Helper()
	if err := f.Truncate(0); err != nil {
		t.Fatalf("Truncate(0): %v", err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatalf("Seek(0): %v", err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatalf("Write: %v", err)
	}
}

func TestPropV3JournalRoundTripAndTornWritePrefixPreservation(t *testing.T) {
	const iterations = 500
	rng := rand.New(rand.NewPCG(0x7a11c0de, 0x3b2a1908))
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "prop-v3.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })

	for iter := range iterations {
		// Reset file for this trial.
		writeTruncatedFile(t, f, nil)

		// Empty file invariant.
		emptySt, err := readLockState(f)
		if err != nil || !emptySt.empty || emptySt.valid {
			t.Fatalf("iter %d: empty file got st=%+v err=%v", iter, emptySt, err)
		}

		// 1. Append 2..4 valid records and verify round-trip after each append.
		count := 2 + rng.IntN(3)
		states := make([]hlsLockState, count)
		offsets := make([]int64, count+1)
		for i := range count {
			st := propRandLockState(rng)
			states[i] = st
			if err := appendLockState(f, st); err != nil {
				t.Fatalf("iter %d rec %d: appendLockState(%+v): %v", iter, i, st, err)
			}
			got, err := readLockState(f)
			if err != nil {
				t.Fatalf("iter %d rec %d: readLockState: %v", iter, i, err)
			}
			if got != st {
				t.Fatalf("iter %d rec %d: round-trip mismatch\ngot:  %+v\nwant: %+v", iter, i, got, st)
			}
			info, err := f.Stat()
			if err != nil {
				t.Fatalf("iter %d rec %d: Stat: %v", iter, i, err)
			}
			offsets[i+1] = info.Size()
		}

		fullBytes, err := os.ReadFile(lockPath)
		if err != nil {
			t.Fatalf("iter %d: ReadFile: %v", iter, err)
		}
		prevEnd := int(offsets[count-1])
		fullEnd := len(fullBytes)
		if prevEnd <= 0 || prevEnd >= fullEnd {
			t.Fatalf("iter %d: unexpected offsets prevEnd=%d fullEnd=%d", iter, prevEnd, fullEnd)
		}

		// 2. Arbitrary torn-write prefix truncation of the last record (prevEnd..fullEnd-1)
		// must preserve the immediately previous valid record.
		prevWant := states[count-2]
		cutPoints := []int{
			prevEnd,
			prevEnd + 1,
			fullEnd - 1, // missing trailing '\n'
			prevEnd + rng.IntN(fullEnd-prevEnd),
		}
		for _, cut := range cutPoints {
			if cut < prevEnd || cut >= fullEnd {
				continue
			}
			writeTruncatedFile(t, f, fullBytes[:cut])
			got, err := readLockState(f)
			if err != nil {
				t.Fatalf("iter %d cut=%d: readLockState: %v", iter, cut, err)
			}
			if got != prevWant {
				t.Fatalf("iter %d cut=%d: torn tail lost previous record\ngot:  %+v\nwant: %+v", iter, cut, got, prevWant)
			}
		}

		// 3. Appending a new valid record directly onto a torn (unterminated) tail
		// must recover cleanly without the torn tail fusing into the new record.
		tornCut := prevEnd + 1 + rng.IntN(max(1, fullEnd-prevEnd-1))
		if tornCut >= fullEnd {
			tornCut = fullEnd - 1
		}
		writeTruncatedFile(t, f, fullBytes[:tornCut])
		recoveredSt := propRandLockState(rng)
		if err := appendLockState(f, recoveredSt); err != nil {
			t.Fatalf("iter %d: append after torn tail: %v", iter, err)
		}
		gotAfterHeal, err := readLockState(f)
		if err != nil || gotAfterHeal != recoveredSt {
			t.Fatalf("iter %d: append after torn tail got=%+v err=%v, want=%+v", iter, gotAfterHeal, err, recoveredSt)
		}

		// 4. Corrupted CRC on the trailing complete line must fall back to prevWant.
		corrupt := append([]byte(nil), fullBytes...)
		tailStart := prevEnd
		v3Idx := strings.Index(string(corrupt[tailStart:]), ffmpegHLSLockV3Prefix)
		if v3Idx < 0 {
			t.Fatalf("iter %d: missing v3 prefix in tail %q", iter, string(corrupt[tailStart:]))
		}
		crcPos := tailStart + v3Idx + len(ffmpegHLSLockV3Prefix) + rng.IntN(8)
		if corrupt[crcPos] == '0' {
			corrupt[crcPos] = '1'
		} else {
			corrupt[crcPos] = '0'
		}
		writeTruncatedFile(t, f, corrupt)
		gotCorrupt, err := readLockState(f)
		if err != nil {
			t.Fatalf("iter %d: readLockState(corrupt CRC): %v", iter, err)
		}
		if gotCorrupt != prevWant {
			t.Fatalf("iter %d: corrupted CRC tail did not preserve previous record\ngot:  %+v\nwant: %+v", iter, gotCorrupt, prevWant)
		}

		// 5. Torn first record (any byte truncation 1..len(firstRec)-1) -> valid == false.
		firstRec := []byte(formatLockStateV3Record(states[0]))
		firstCuts := []int{1, len(firstRec) - 1, 1 + rng.IntN(len(firstRec)-1)}
		for _, cut := range firstCuts {
			writeTruncatedFile(t, f, firstRec[:cut])
			gotFirst, err := readLockState(f)
			if err != nil {
				t.Fatalf("iter %d firstCut=%d: readLockState: %v", iter, cut, err)
			}
			if gotFirst.valid || gotFirst.empty {
				t.Fatalf("iter %d firstCut=%d: torn first record unexpectedly valid/empty: %+v", iter, cut, gotFirst)
			}
		}
	}
}

func propRandTornV3Suffix(rng *rand.Rand) string {
	var lines []string
	nLines := 1 + rng.IntN(3)
	for range nLines {
		switch rng.IntN(5) {
		case 0:
			lines = append(lines, "")
		case 1:
			lines = append(lines, "v")
		case 2:
			lines = append(lines, "v3")
		case 3:
			rec := strings.TrimSuffix(formatLockStateV3Record(propRandLockState(rng)), "\n")
			cut := len(ffmpegHLSLockV3Prefix) + rng.IntN(max(1, len(rec)-len(ffmpegHLSLockV3Prefix)-1))
			lines = append(lines, rec[:cut])
		default:
			// Bad CRC v3 line (syntactically torn/unverified v3 suffix).
			lines = append(lines, fmt.Sprintf("%sdeadbeef nonce=%s", ffmpegHLSLockV3Prefix, propRandNonce(rng)))
		}
	}
	return strings.Join(lines, "\n")
}

func propRandNonV3GarbageLine(rng *rand.Rand) string {
	const chars = "abcdefghijkmnpqrstuwxyz0123456789_=:/!@#"
	for {
		n := 1 + rng.IntN(24)
		var b strings.Builder
		b.Grow(n)
		for range n {
			b.WriteByte(chars[rng.IntN(len(chars))])
		}
		s := b.String()
		trimmed := strings.TrimSpace(s)
		if trimmed != "" && !isTornV3Line(trimmed) && !strings.HasPrefix(trimmed, "nonce=") && !strings.HasPrefix(trimmed, "dir_id=") && !strings.HasPrefix(trimmed, "finalizing=") {
			return s
		}
	}
}

func TestPropLegacyLockAndTornV3UpgradeResilience(t *testing.T) {
	const iterations = 500
	rng := rand.New(rand.NewPCG(0x11223344, 0x55667788))
	dir := t.TempDir()
	f, err := os.OpenFile(filepath.Join(dir, "prop-legacy.lock"), os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })

	for iter := range iterations {
		nonce := propRandNonce(rng)
		tornSuffix := propRandTornV3Suffix(rng)
		if !isEmptyOrTornV3Suffix(tornSuffix) {
			t.Fatalf("iter %d: expected isEmptyOrTornV3Suffix(%q) == true", iter, tornSuffix)
		}

		// 1. V1 + torn V3 upgrade suffix succeeds and preserves V1 nonce.
		v1Content := nonce + "\n" + tornSuffix
		writeTruncatedFile(t, f, []byte(v1Content))
		gotV1, err := readLockState(f)
		if err != nil || !gotV1.valid || gotV1.legacyDirID || gotV1.nonce != nonce {
			t.Fatalf("iter %d: v1+tornV3 got=%+v err=%v, want valid nonce=%q", iter, gotV1, err, nonce)
		}

		// 2. V2 + torn V3 upgrade suffix succeeds with legacyDirID == true.
		dirID := propRandDirID(rng)
		var v2Builder strings.Builder
		v2Builder.WriteString(ffmpegHLSLockV2Header + "\n")
		v2Builder.WriteString("nonce=" + nonce + "\n")
		v2Builder.WriteString("dir_id=" + dirID + "\n")
		wantFinalizing := ""
		if rng.IntN(2) == 0 {
			wantFinalizing = propRandDirID(rng)
			v2Builder.WriteString("finalizing=" + wantFinalizing + "\n")
		}
		v2Prefix := v2Builder.String()
		writeTruncatedFile(t, f, []byte(v2Prefix+tornSuffix))
		gotV2, err := readLockState(f)
		if err != nil || !gotV2.valid || !gotV2.legacyDirID || gotV2.nonce != nonce || gotV2.dirID != dirID || gotV2.finalizing != wantFinalizing {
			t.Fatalf("iter %d: v2+tornV3 got=%+v err=%v, want legacy nonce=%q dirID=%q finalizing=%q",
				iter, gotV2, err, nonce, dirID, wantFinalizing)
		}

		// 3. Non-v3 garbage suffix must fail closed for both isEmptyOrTornV3Suffix and readLockState.
		garbage := propRandNonV3GarbageLine(rng)
		if isEmptyOrTornV3Suffix(garbage) {
			t.Fatalf("iter %d: isEmptyOrTornV3Suffix(%q) unexpectedly true", iter, garbage)
		}
		if isEmptyOrTornV3Suffix(tornSuffix + "\n" + garbage) {
			t.Fatalf("iter %d: isEmptyOrTornV3Suffix(torn+garbage) unexpectedly true", iter)
		}

		writeTruncatedFile(t, f, []byte(nonce+"\n"+garbage+"\n"))
		badV1, err := readLockState(f)
		if err != nil || badV1.valid {
			t.Fatalf("iter %d: v1+garbage must fail closed, got=%+v err=%v", iter, badV1, err)
		}

		writeTruncatedFile(t, f, []byte(v2Prefix+garbage+"\n"))
		badV2, err := readLockState(f)
		if err != nil || badV2.valid {
			t.Fatalf("iter %d: v2+garbage must fail closed, got=%+v err=%v", iter, badV2, err)
		}

		// 4. V2 with a torn v3 line followed by non-v3 garbage must also fail closed.
		writeTruncatedFile(t, f, []byte(v2Prefix+"v3 deadbeef\n"+garbage+"\n"))
		badV2Mixed, err := readLockState(f)
		if err != nil || badV2Mixed.valid {
			t.Fatalf("iter %d: v2+tornV3+garbage must fail closed, got=%+v err=%v", iter, badV2Mixed, err)
		}

		// 5. Standalone non-v3 garbage file must fail closed.
		writeTruncatedFile(t, f, []byte(garbage+"\n"))
		badRaw, err := readLockState(f)
		if err != nil || badRaw.valid {
			t.Fatalf("iter %d: standalone garbage must fail closed, got=%+v err=%v", iter, badRaw, err)
		}
	}
}

func TestPropPathComponentAndArtifactSafety(t *testing.T) {
	const iterations = 500
	rng := rand.New(rand.NewPCG(0xdeadbeef, 0xcafebabe))

	forbiddenChars := []string{"/", `\`, ":", "\x00"}
	validExts := []string{".m3u8", ".ts", ".m4s", ".mp4", ".M3U8", ".TS", ".M4S", ".MP4"}
	unknownExts := []string{".txt", ".sh", ".exe", ".bak", ".mkv", ".jpg", ".json", ".lock", ".tmp", ".ts.bak", ".m3u8.tmp.tmp", ".mp4.old"}

	randSafeAtom := func() string {
		const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-."
		for {
			n := 1 + rng.IntN(16)
			var b strings.Builder
			for range n {
				b.WriteByte(chars[rng.IntN(len(chars))])
			}
			s := b.String()
			if s != "." && s != ".." {
				return s
			}
		}
	}

	assertSafetyInvariants := func(s string) {
		safe := isSafeSinglePathComponent(s)
		hasForbidden := s == "" || s == "." || s == ".." || strings.ContainsAny(s, `/\:`+"\x00")
		if safe == hasForbidden {
			t.Fatalf("isSafeSinglePathComponent(%q) = %v, hasForbidden = %v", s, safe, hasForbidden)
		}
		cand := isCandidateFFmpegHLSDirName(s)
		lock := isNamespaceLockFileName(s)
		artifact := isExpectedFlatHLSArtifact(s)
		if !safe && (cand || lock || artifact) {
			t.Fatalf("unsafe component %q accepted: cand=%v lock=%v artifact=%v", s, cand, lock, artifact)
		}
		if lock {
			if !strings.HasSuffix(s, ffmpegHLSLockFileSuffix) {
				t.Fatalf("isNamespaceLockFileName(%q) true without %q suffix", s, ffmpegHLSLockFileSuffix)
			}
			trimmed := strings.TrimSuffix(s, ffmpegHLSLockFileSuffix)
			if !isCandidateFFmpegHLSDirName(trimmed) {
				t.Fatalf("implication violated: isNamespaceLockFileName(%q)=true but isCandidateFFmpegHLSDirName(%q)=false", s, trimmed)
			}
			if cand {
				t.Fatalf("lock name %q must not also be candidate dir name", s)
			}
		}
	}

	// Deterministic corner cases.
	for _, corner := range []string{
		"", ".", "..", "/", `\`, ":", "\x00",
		ffmpegHLSTempDirPrefix,
		ffmpegHLSTempDirPrefix + ffmpegHLSLockFileSuffix,
		ffmpegHLSIDFileName, ffmpegHLSLockFileName, ffmpegHLSLockTempName,
		".m3u8", ".ts", ".m4s", ".mp4", ".ts.tmp", ".m3u8.TMP",
		"index.m3u8", "seg000.ts.tmp", "../index.m3u8", "a/b.ts", `a\b.ts`, "C:index.m3u8", "index.m3u8\x00",
	} {
		assertSafetyInvariants(corner)
	}

	for iter := range iterations {
		stem := randSafeAtom()

		// 1. Adversarial injection of forbidden chars into otherwise valid names.
		bad := forbiddenChars[rng.IntN(len(forbiddenChars))]
		ext := validExts[rng.IntN(len(validExts))]
		for _, poisoned := range []string{
			stem + bad + ext,
			bad + stem + ext,
			ffmpegHLSTempDirPrefix + stem + bad,
			ffmpegHLSTempDirPrefix + stem + bad + ffmpegHLSLockFileSuffix,
			stem + ext + bad,
		} {
			assertSafetyInvariants(poisoned)
			if isSafeSinglePathComponent(poisoned) {
				t.Fatalf("iter %d: poisoned name %q passed isSafeSinglePathComponent", iter, poisoned)
			}
		}

		// 2. Candidate dir <-> namespace lock equivalence & double-lock rejection.
		if !strings.HasSuffix(stem, ffmpegHLSLockFileSuffix) {
			dirName := ffmpegHLSTempDirPrefix + stem
			assertSafetyInvariants(dirName)
			if !isCandidateFFmpegHLSDirName(dirName) {
				t.Fatalf("iter %d: expected candidate dir %q", iter, dirName)
			}
			lockName := dirName + ffmpegHLSLockFileSuffix
			assertSafetyInvariants(lockName)
			if !isNamespaceLockFileName(lockName) {
				t.Fatalf("iter %d: expected namespace lock %q", iter, lockName)
			}
			doubleLock := lockName + ffmpegHLSLockFileSuffix
			assertSafetyInvariants(doubleLock)
			if isNamespaceLockFileName(doubleLock) {
				t.Fatalf("iter %d: double lock %q must be rejected", iter, doubleLock)
			}
		}

		// 3. Valid flat HLS artifacts (with optional .tmp suffix in any case).
		tmpSuffix := ""
		switch rng.IntN(3) {
		case 1:
			tmpSuffix = ".tmp"
		case 2:
			tmpSuffix = ".TMP"
		}
		validArt := stem + ext + tmpSuffix
		assertSafetyInvariants(validArt)
		if !isExpectedFlatHLSArtifact(validArt) {
			t.Fatalf("iter %d: expected valid flat HLS artifact %q", iter, validArt)
		}

		// 4. Unknown extensions must be rejected.
		uExt := unknownExts[rng.IntN(len(unknownExts))]
		badArt := stem + uExt
		assertSafetyInvariants(badArt)
		if badArt != ffmpegHLSIDFileName && badArt != ffmpegHLSLockFileName && badArt != ffmpegHLSLockTempName {
			if isExpectedFlatHLSArtifact(badArt) {
				t.Fatalf("iter %d: unknown extension artifact %q must be rejected", iter, badArt)
			}
		}

		// 5. Bare extension without stem must be rejected.
		bareArt := ext + tmpSuffix
		assertSafetyInvariants(bareArt)
		if isExpectedFlatHLSArtifact(bareArt) {
			t.Fatalf("iter %d: bare extension %q must be rejected", iter, bareArt)
		}
	}
}

func TestPropCanonicalizeFFmpegInputScheme(t *testing.T) {
	const iterations = 500
	rng := rand.New(rand.NewPCG(0x42424242, 0x99887766))

	supportedSchemes := append(append([]string(nil), ffmpegOnlyStreamSchemes...), "http://", "https://")

	randomizeCase := func(s string) string {
		var b strings.Builder
		b.Grow(len(s))
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c >= 'a' && c <= 'z' && rng.IntN(2) == 0 {
				c -= 'a' - 'A'
			}
			b.WriteByte(c)
		}
		return b.String()
	}

	randURLTail := func() string {
		const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~:/?#@!$&'()*+,;=%"
		n := 4 + rng.IntN(40)
		var b strings.Builder
		b.Grow(n)
		b.WriteString("Host.Example.Test:8443/")
		for range n {
			b.WriteByte(chars[rng.IntN(len(chars))])
		}
		return b.String()
	}

	for iter := range iterations {
		// 1. Supported remote schemes: mixed-case scheme lowercased, tail preserved byte-for-byte, idempotent.
		scheme := supportedSchemes[rng.IntN(len(supportedSchemes))]
		mixedScheme := randomizeCase(scheme)
		tail := randURLTail()
		padLeft := ""
		padRight := ""
		if rng.IntN(3) == 0 {
			padLeft = "  "
		}
		if rng.IntN(3) == 0 {
			padRight = "\t "
		}
		raw := padLeft + mixedScheme + tail + padRight
		got := canonicalizeFFmpegInputScheme(raw)
		want := scheme + tail
		if got != want {
			t.Fatalf("iter %d: canonicalizeFFmpegInputScheme(%q) = %q, want %q", iter, raw, got, want)
		}
		if got2 := canonicalizeFFmpegInputScheme(got); got2 != got {
			t.Fatalf("iter %d: not idempotent on remote URL: f(f(%q)) = %q != %q", iter, raw, got2, got)
		}

		// 2. Local paths must be returned completely untouched (and idempotent).
		var local string
		switch rng.IntN(6) {
		case 0:
			local = "/Users/Media/HTTP/Clip_" + propRandHex(rng, 4) + ".TS"
		case 1:
			local = "relative/SRT/Video_" + propRandHex(rng, 4) + ".mp4"
		case 2:
			local = `C:\Videos\RTSP\Clip_` + propRandHex(rng, 4) + `.MKV`
		case 3:
			local = "FILE:///TMP/Stream_" + propRandHex(rng, 4) + ".m3u8"
		case 4:
			local = "  /tmp/space-prefixed-" + propRandHex(rng, 4) + ".ts  "
		default:
			local = `\\Server\Share\Clip_` + propRandHex(rng, 4) + `.mp4`
		}
		if gotLocal := canonicalizeFFmpegInputScheme(local); gotLocal != local {
			t.Fatalf("iter %d: local path mutated: got %q, want %q", iter, gotLocal, local)
		}

		// 3. Unsupported schemes must also stay untouched and idempotent.
		unknown := randomizeCase("ftp://") + tail
		if gotUnknown := canonicalizeFFmpegInputScheme(unknown); gotUnknown != unknown {
			t.Fatalf("iter %d: unsupported scheme mutated: got %q, want %q", iter, gotUnknown, unknown)
		}
	}
}

func TestPropDASHScopeLeasesAndValidDASHPath(t *testing.T) {
	const iterations = 500
	rng := rand.New(rand.NewPCG(0x5a5a5a5a, 0xa5a5a5a5))

	// Part A: dashScopeLeases static vs dynamic TTL & structural invariants.
	t.Run("ScopeLeasesTTLAndStructure", func(t *testing.T) {
		now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
		leases := dashScopeLeases{now: func() time.Time { return now }}

		type modelLease struct {
			expiresAt time.Time // zero for static
			xlinkKey  [sha256.Size]byte
		}
		expected := make(map[string]modelLease)

		checkStructure := func(step int) {
			if len(leases.byToken) > maxDASHScopeLeases {
				t.Fatalf("step %d: len(byToken)=%d > max %d", step, len(leases.byToken), maxDASHScopeLeases)
			}
			if leases.expiring.Len()+leases.static.Len() != len(leases.byToken) {
				t.Fatalf("step %d: list len mismatch expiring=%d static=%d byToken=%d",
					step, leases.expiring.Len(), leases.static.Len(), len(leases.byToken))
			}
			for el := leases.expiring.Front(); el != nil; el = el.Next() {
				l := el.Value.(dashScopeLease)
				if l.expiresAt.IsZero() {
					t.Fatalf("step %d: expiring list contains static lease %q", step, l.token)
				}
				if leases.byToken[l.token] != el {
					t.Fatalf("step %d: byToken[%q] mismatch for expiring lease", step, l.token)
				}
				if !now.Before(l.expiresAt) {
					t.Fatalf("step %d: expired dynamic lease %q survived prune (now=%v exp=%v)", step, l.token, now, l.expiresAt)
				}
			}
			for el := leases.static.Front(); el != nil; el = el.Next() {
				l := el.Value.(dashScopeLease)
				if !l.expiresAt.IsZero() {
					t.Fatalf("step %d: static list contains expiring lease %q", step, l.token)
				}
				if leases.byToken[l.token] != el {
					t.Fatalf("step %d: byToken[%q] mismatch for static lease", step, l.token)
				}
			}
			for xk, el := range leases.byXLink {
				l := el.Value.(dashScopeLease)
				if l.xlinkKey != xk || leases.byToken[l.token] != el {
					t.Fatalf("step %d: stale byXLink entry for token %q", step, l.token)
				}
			}
			// Compare exact live set with reference model (total tokens stays well below maxDASHScopeLeases here).
			if len(leases.byToken) != len(expected) {
				t.Fatalf("step %d: live lease count = %d, want %d", step, len(leases.byToken), len(expected))
			}
			for tok, want := range expected {
				el, ok := leases.byToken[tok]
				if !ok {
					t.Fatalf("step %d: missing expected lease %q (static=%v)", step, tok, want.expiresAt.IsZero())
				}
				got := el.Value.(dashScopeLease)
				if !got.expiresAt.Equal(want.expiresAt) {
					t.Fatalf("step %d: lease %q expiresAt=%v, want %v", step, tok, got.expiresAt, want.expiresAt)
				}
			}
		}

		pruneModel := func() {
			for tok, m := range expected {
				if !m.expiresAt.IsZero() && !now.Before(m.expiresAt) {
					delete(expected, tok)
				}
			}
		}

		tokenPool := make([]string, 64)
		for i := range tokenPool {
			tokenPool[i] = fmt.Sprintf("tok-%02d", i)
		}

		for step := range iterations {
			switch rng.IntN(6) {
			case 0, 1: // Publish dynamic batch (TTL = dashScopeTTL).
				batch := make(map[string][sha256.Size]byte)
				n := 1 + rng.IntN(4)
				for range n {
					tok := tokenPool[rng.IntN(len(tokenPool))]
					var xk [sha256.Size]byte
					if rng.IntN(2) == 0 {
						xk = dashXLinkKey("https://cdn.example/"+tok, false)
					}
					batch[tok] = xk
					expected[tok] = modelLease{expiresAt: now.Add(dashScopeTTL), xlinkKey: xk}
				}
				leases.publish(batch, false)
				pruneModel()
			case 2, 3: // Publish static batch (no TTL expiry).
				batch := make(map[string][sha256.Size]byte)
				n := 1 + rng.IntN(4)
				for range n {
					tok := tokenPool[rng.IntN(len(tokenPool))]
					var xk [sha256.Size]byte
					if rng.IntN(2) == 0 {
						xk = dashXLinkKey("https://cdn.example/"+tok, true)
					}
					batch[tok] = xk
					expected[tok] = modelLease{expiresAt: time.Time{}, xlinkKey: xk}
				}
				leases.publish(batch, true)
				pruneModel()
			case 4: // Advance clock (including huge jumps past dashScopeTTL).
				var delta time.Duration
				switch rng.IntN(4) {
				case 0:
					delta = time.Duration(rng.IntN(3600)) * time.Second
				case 1:
					delta = dashScopeTTL - time.Second
				case 2:
					delta = dashScopeTTL
				default:
					delta = 365 * 24 * time.Hour // static leases must survive even years!
				}
				now = now.Add(delta)
				leases.prune(now)
				pruneModel()
			case 5: // Touch a random static lease or clear occasionally.
				if rng.IntN(25) == 0 {
					leases.clear()
					clear(expected)
				} else if el := leases.static.Front(); el != nil {
					leases.touchStatic(el)
				}
				leases.prune(now)
				pruneModel()
			}
			checkStructure(step)
		}

		// Capacity cap & LRU touch check: exceed maxDASHScopeLeases with static entries.
		leases.clear()
		pinnedTok := "pinned-static-0"
		leases.publish(map[string][sha256.Size]byte{pinnedTok: {}}, true)
		batch := make(map[string][sha256.Size]byte, maxDASHScopeLeases)
		for i := range maxDASHScopeLeases - 1 {
			batch[fmt.Sprintf("cap-%d", i)] = [sha256.Size]byte{}
		}
		leases.publish(batch, true)
		// Touch pinnedTok so it moves to the MRU back before overflow eviction.
		leases.touchStatic(leases.byToken[pinnedTok])
		leases.publish(map[string][sha256.Size]byte{"overflow-1": {}, "overflow-2": {}}, true)
		if len(leases.byToken) != maxDASHScopeLeases {
			t.Fatalf("capacity cap failed: len(byToken)=%d, want %d", len(leases.byToken), maxDASHScopeLeases)
		}
		if leases.byToken[pinnedTok] == nil {
			t.Fatalf("recently touched static lease %q was unexpectedly evicted", pinnedTok)
		}
	})

	// Part B: validDASHPath confinement property.
	t.Run("ValidDASHPathConfinement", func(t *testing.T) {
		safeSegChars := "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-~!$&'()*+,;=:@%"
		randSafeSeg := func() string {
			for {
				n := 1 + rng.IntN(14)
				var b strings.Builder
				for range n {
					b.WriteByte(safeSegChars[rng.IntN(len(safeSegChars))])
				}
				s := b.String()
				if s != "." && s != ".." {
					return s
				}
			}
		}

		for iter := range iterations {
			// 1. Clean absolute paths must be accepted.
			segCount := 1 + rng.IntN(5)
			segs := make([]string, segCount)
			for i := range segs {
				segs[i] = randSafeSeg()
			}
			clean := "/" + strings.Join(segs, "/")
			if !validDASHPath(clean) {
				t.Fatalf("iter %d: clean DASH path %q rejected", iter, clean)
			}

			// 2. Missing leading slash must be rejected.
			rel := strings.TrimPrefix(clean, "/")
			if validDASHPath(rel) {
				t.Fatalf("iter %d: relative path %q accepted", iter, rel)
			}

			// 3. Dot / dot-dot segments anywhere in the path must be rejected.
			dot := "."
			if rng.IntN(2) == 0 {
				dot = ".."
			}
			pos := rng.IntN(len(segs) + 1)
			withDot := make([]string, 0, len(segs)+1)
			withDot = append(withDot, segs[:pos]...)
			withDot = append(withDot, dot)
			withDot = append(withDot, segs[pos:]...)
			dotPath := "/" + strings.Join(withDot, "/")
			if validDASHPath(dotPath) {
				t.Fatalf("iter %d: dot-segment traversal path %q accepted", iter, dotPath)
			}

			// 4. Backslash anywhere must be rejected.
			bsPos := 1 + rng.IntN(len(clean))
			withBS := clean[:bsPos] + `\` + clean[bsPos:]
			if validDASHPath(withBS) {
				t.Fatalf("iter %d: backslash path %q accepted", iter, withBS)
			}

			// 5. Any ASCII control byte (0x00..0x1f or 0x7f) must be rejected.
			ctrl := byte(rng.IntN(0x21))
			if ctrl == 0x20 {
				ctrl = 0x7f
			}
			cPos := 1 + rng.IntN(len(clean))
			withCtrl := clean[:cPos] + string([]byte{ctrl}) + clean[cPos:]
			if validDASHPath(withCtrl) {
				t.Fatalf("iter %d: control-byte path %q accepted", iter, withCtrl)
			}
		}
	})
}

func FuzzReadLockState(f *testing.F) {
	validNonce := ffmpegHLSNoncePrefix + "0123456789abcdef0123456789abcdef"
	validStage := "fedcba9876543210fedcba9876543210"
	v3Rec := formatLockStateV3Record(hlsLockState{
		nonce:      validNonce,
		stageTok:   validStage,
		dirID:      "apfs:1:2:3",
		finalizing: "apfs:1:2:3",
	})

	f.Add([]byte(""))
	f.Add([]byte(validNonce + "\n"))
	f.Add([]byte(validNonce + "\nv3 "))
	f.Add([]byte(ffmpegHLSLockV2Header + "\nnonce=" + validNonce + "\ndir_id=unix:1:2\n"))
	f.Add([]byte(ffmpegHLSLockV2Header + "\nnonce=" + validNonce + "\ndir_id=unix:1:2\nv3 dead"))
	f.Add([]byte(v3Rec))
	f.Add([]byte(v3Rec[:len(v3Rec)-1]))
	f.Add([]byte(v3Rec + "\n" + v3Rec[:12]))
	f.Add([]byte("v3 00000000 nonce=" + validNonce + "\n"))
	f.Add(make([]byte, maxFFmpegHLSLockFileLen+10))

	f.Fuzz(func(t *testing.T, data []byte) {
		tmp, err := os.CreateTemp(t.TempDir(), "fuzz-lock-*")
		if err != nil {
			t.Fatalf("CreateTemp: %v", err)
		}
		defer tmp.Close()

		if _, err := tmp.Write(data); err != nil {
			t.Fatalf("Write: %v", err)
		}
		st, err := readLockState(tmp)
		if err != nil {
			t.Fatalf("readLockState unexpected error: %v", err)
		}
		if len(data) == 0 {
			if !st.empty || st.valid {
				t.Fatalf("empty input returned %+v", st)
			}
			return
		}
		if len(data) > maxFFmpegHLSLockFileLen {
			if st.valid || st.empty {
				t.Fatalf("oversized input (%d bytes) must fail closed, got %+v", len(data), st)
			}
			return
		}
		if st.valid {
			if st.empty {
				t.Fatalf("valid state cannot also be empty: %+v", st)
			}
			if !isValidSessionNonce(st.nonce) {
				t.Fatalf("valid state returned invalid nonce %q", st.nonce)
			}
			if st.stageTok != "" && !isValidHexToken32(st.stageTok) {
				t.Fatalf("valid state returned invalid stageTok %q", st.stageTok)
			}
			if st.dirID != "" && !isValidDirIDField(st.dirID) {
				t.Fatalf("valid state returned invalid dirID %q", st.dirID)
			}
			if st.finalizing != "" && !isValidDirIDField(st.finalizing) {
				t.Fatalf("valid state returned invalid finalizing %q", st.finalizing)
			}
		}
		// Determinism: re-reading the same file must return identical state.
		st2, err2 := readLockState(tmp)
		if err2 != nil || st2 != st {
			t.Fatalf("non-deterministic readLockState: first=%+v second=%+v err=%v", st, st2, err2)
		}
	})
}

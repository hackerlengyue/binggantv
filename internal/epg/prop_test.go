package epg

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

func TestPropParseXtreamTimezone(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xef97200e, 0x1a2b3c4d))
	refInstant := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)

	// 1. Valid IANA zones (including whitespace and optional leading '|').
	ianaZones := []string{
		"UTC", "GMT", "Etc/UTC", "Etc/GMT", "Etc/GMT+5", "Etc/GMT-8",
		"Asia/Shanghai", "Asia/Tokyo", "Asia/Kolkata", "Asia/Kathmandu",
		"America/New_York", "America/Los_Angeles", "America/Sao_Paulo",
		"America/Argentina/Buenos_Aires", "America/St_Johns",
		"Europe/London", "Europe/Berlin", "Europe/Moscow",
		"Pacific/Auckland", "Pacific/Chatham", "Pacific/Kiritimati", "Pacific/Pago_Pago",
		"Australia/Lord_Howe", "Africa/Johannesburg",
	}
	for _, z := range ianaZones {
		for _, variant := range []string{z, "  " + z + "\t", "|" + z, " | " + z + " "} {
			loc := ParseXtreamTimezone(variant)
			if loc == nil {
				t.Fatalf("ParseXtreamTimezone(%q) = nil, want valid IANA location", variant)
			}
		}
	}

	// 2. UTC / GMT / Z variants always resolve to offset 0 (time.UTC).
	utcForms := []string{
		"UTC", "utc", "Utc", "GMT", "gmt", "Gmt", "Z", "z",
		"|UTC", "|gmt", "|Z", ":UTC", ":gmt", ":z", "  UTC  ", "\t:GMT\n",
		"+00:00", "-00:00", "+0000", "-0000", "UTC+0", "UTC-0", "UTC+00:00", "GMT-00:00", "GMT+0",
	}
	for _, raw := range utcForms {
		loc := ParseXtreamTimezone(raw)
		if loc == nil {
			t.Fatalf("ParseXtreamTimezone(%q) = nil, want UTC", raw)
		}
		_, off := refInstant.In(loc).Zone()
		if off != 0 {
			t.Fatalf("ParseXtreamTimezone(%q) offset = %d, want 0", raw, off)
		}
	}

	// 3. Valid offsets across [-14:00, +14:00] in all supported formats.
	signs := []byte{'+', '-'}
	for range 300 {
		sign := signs[rng.IntN(2)]
		h := rng.IntN(15) // 0..14
		m := 0
		if h < 14 {
			m = rng.IntN(60)
		}
		wantOff := h*3600 + m*60
		if sign == '-' {
			wantOff = -wantOff
		}

		candidates := []string{
			fmt.Sprintf("%c%02d:%02d", sign, h, m),
			fmt.Sprintf("%c%02d%02d", sign, h, m),
			fmt.Sprintf("UTC%c%02d:%02d", sign, h, m),
			fmt.Sprintf("gmt%c%d:%02d", sign, h, m),
			fmt.Sprintf("  |%c%02d:%02d  ", sign, h, m),
		}
		if m == 0 {
			candidates = append(candidates,
				fmt.Sprintf("UTC%c%d", sign, h),
				fmt.Sprintf("GMT%c%02d", sign, h),
			)
		}
		for _, raw := range candidates {
			loc := ParseXtreamTimezone(raw)
			if loc == nil {
				t.Fatalf("ParseXtreamTimezone(%q) = nil, want offset %d", raw, wantOff)
			}
			_, gotOff := refInstant.In(loc).Zone()
			if gotOff != wantOff {
				t.Fatalf("ParseXtreamTimezone(%q) offset = %d, want %d", raw, gotOff, wantOff)
			}
		}
	}

	// 4. Rejections: "local", >64 chars, out-of-range offsets, invalid chars.
	fixedRejects := []string{
		"", "   ", "|", ":", "| ",
		"local", "Local", "LOCAL", " local ", "|local", "|LOCAL", ":local",
		strings.Repeat("A", 65),
		"Asia/" + strings.Repeat("a", 60),
		"+" + strings.Repeat("0", 64),
		"+14:01", "-14:01", "+14:30", "-14:59", "+15:00", "-15:00", "+24:00", "-99:00",
		"UTC+14:01", "GMT-14:01", "UTC+15", "GMT-15", "UTC+25:00",
		"+00:60", "-01:60", "+08:99", "UTC+5:60", "GMT-0:60",
		"+8:00", "-8:00", "+8", "-8", "+080", "+08:0", "UTC+08:0", "UTC+0800",
		"Asia/Shanghai;rm", "Asia/\nShanghai", "Asia/Shanghai\x00", "Asia/Shang hai",
		"../UTC", "Asia/..", "Asia/Shanghai?x=1", "America/New:York", "Europe/Bérlin",
		"12345", "////", "----", "+--+",
	}
	for _, raw := range fixedRejects {
		if loc := ParseXtreamTimezone(raw); loc != nil {
			t.Fatalf("ParseXtreamTimezone(%q) = %v, want nil", raw, loc)
		}
	}

	// Randomized out-of-range offsets and invalid characters.
	badChars := []byte{';', ':', '?', '#', ' ', '\t', '\r', '\n', '\x00', '.', '$', '@', '\\', '(', ')'}
	for range 200 {
		sign := signs[rng.IntN(2)]
		var raw string
		switch rng.IntN(4) {
		case 0: // h > 14
			h := 15 + rng.IntN(85)
			m := rng.IntN(60)
			raw = fmt.Sprintf("%c%02d:%02d", sign, h, m)
		case 1: // h == 14, m > 0
			m := 1 + rng.IntN(59)
			raw = fmt.Sprintf("%c14:%02d", sign, m)
		case 2: // m >= 60
			h := rng.IntN(15)
			m := 60 + rng.IntN(40)
			raw = fmt.Sprintf("%c%02d:%02d", sign, h, m)
		case 3: // Valid IANA name polluted with an invalid byte
			base := ianaZones[rng.IntN(len(ianaZones))]
			ch := badChars[rng.IntN(len(badChars))]
			pos := 1 + rng.IntN(max(1, len(base)-1))
			if pos > len(base) {
				pos = len(base)
			}
			raw = base[:pos] + string(ch) + base[pos:]
		}
		if loc := ParseXtreamTimezone(raw); loc != nil {
			t.Fatalf("ParseXtreamTimezone(%q) = %v, want nil", raw, loc)
		}
	}
}

func TestPropXtreamNaiveWallClockShift(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x2026c10c, 0x0ff5e7))

	// 1. Fixed offsets in [-14:00, +14:00]: naive wall-clock timestamps parsed in Z
	// must shift the UTC instant by exactly -offset(Z).
	for trial := range 300 {
		sign := byte('+')
		if rng.IntN(2) == 0 {
			sign = '-'
		}
		h := rng.IntN(15)
		m := 0
		if h < 14 {
			m = rng.IntN(60)
		}
		offsetSec := h*3600 + m*60
		if sign == '-' {
			offsetSec = -offsetSec
		}

		tzStr := fmt.Sprintf("%c%02d:%02d", sign, h, m)
		if trial%3 == 1 {
			tzStr = fmt.Sprintf("UTC%c%d:%02d", sign, h, m)
		} else if trial%3 == 2 {
			tzStr = fmt.Sprintf("%c%02d%02d", sign, h, m)
		}
		zone := ParseXtreamTimezone(tzStr)
		if zone == nil {
			t.Fatalf("trial %d: ParseXtreamTimezone(%q) = nil", trial, tzStr)
		}

		year := 2024 + rng.IntN(5)
		month := time.Month(1 + rng.IntN(12))
		day := 1 + rng.IntN(28)
		hour := rng.IntN(24)
		minute := rng.IntN(60)
		second := rng.IntN(60)
		dur := time.Duration(1+rng.IntN(240)) * time.Minute

		wallStartUTC := time.Date(year, month, day, hour, minute, second, 0, time.UTC)
		wallStopUTC := wallStartUTC.Add(dur)

		body := fmt.Sprintf(
			`{"epg_listings":[{"channel_id":"ch-%d","start":"%s","end":"%s","title":"Show %d"}]}`,
			trial,
			wallStartUTC.Format("2006-01-02 15:04:05"),
			wallStopUTC.Format("2006-01-02 15:04:05"),
			trial,
		)

		progs, err := ParseXtreamEPGInLocation([]byte(body), zone)
		if err != nil {
			t.Fatalf("trial %d (tz=%s): ParseXtreamEPGInLocation error: %v", trial, tzStr, err)
		}
		if len(progs) != 1 {
			t.Fatalf("trial %d (tz=%s): len(progs) = %d, want 1", trial, tzStr, len(progs))
		}

		shift := -time.Duration(offsetSec) * time.Second
		wantStartUTC := wallStartUTC.Add(shift)
		wantStopUTC := wallStopUTC.Add(shift)
		if !progs[0].Start.UTC().Equal(wantStartUTC) {
			t.Fatalf("trial %d (tz=%s): start UTC = %v, want %v (wall=%v, offset=%ds)",
				trial, tzStr, progs[0].Start.UTC(), wantStartUTC, wallStartUTC, offsetSec)
		}
		if !progs[0].Stop.UTC().Equal(wantStopUTC) {
			t.Fatalf("trial %d (tz=%s): stop UTC = %v, want %v (wall=%v, offset=%ds)",
				trial, tzStr, progs[0].Stop.UTC(), wantStopUTC, wallStopUTC, offsetSec)
		}
		if gotDur := progs[0].Stop.Sub(progs[0].Start); gotDur != dur {
			t.Fatalf("trial %d (tz=%s): duration = %v, want %v", trial, tzStr, gotDur, dur)
		}
	}

	// 2. IANA zones (winter & summer unambiguous dates): UTC instant equals wall - zoneOffset(t).
	ianaZones := []string{"Asia/Shanghai", "America/New_York", "Europe/Berlin", "Australia/Lord_Howe", "Pacific/Chatham"}
	sampleDates := []time.Time{
		time.Date(2026, 1, 15, 14, 30, 0, 0, time.UTC),
		time.Date(2026, 7, 15, 14, 30, 0, 0, time.UTC),
	}
	for _, tz := range ianaZones {
		zone := ParseXtreamTimezone(tz)
		if zone == nil {
			t.Fatalf("ParseXtreamTimezone(%q) = nil", tz)
		}
		for _, wallStartUTC := range sampleDates {
			wallStopUTC := wallStartUTC.Add(45 * time.Minute)
			body := fmt.Sprintf(
				`{"epg_listings":[{"channel_id":"iana","start":"%s","end":"%s","title":"News"}]}`,
				wallStartUTC.Format("2006-01-02 15:04:05"),
				wallStopUTC.Format("2006-01-02 15:04:05"),
			)
			progs, err := ParseXtreamEPGInLocation([]byte(body), zone)
			if err != nil || len(progs) != 1 {
				t.Fatalf("tz=%s date=%v: err=%v len=%d", tz, wallStartUTC, err, len(progs))
			}
			_, off := progs[0].Start.In(zone).Zone()
			wantStartUTC := wallStartUTC.Add(-time.Duration(off) * time.Second)
			if !progs[0].Start.UTC().Equal(wantStartUTC) {
				t.Fatalf("tz=%s: start UTC = %v, want %v (offset=%ds)", tz, progs[0].Start.UTC(), wantStartUTC, off)
			}
		}
	}
}

func FuzzParseXtreamTimezone(f *testing.F) {
	seeds := []string{
		"Asia/Shanghai",
		"America/New_York",
		"UTC",
		"GMT",
		"Z",
		":UTC",
		"|Asia/Tokyo",
		"+08:00",
		"-14:00",
		"+14:00",
		"+14:01",
		"+0530",
		"UTC+8",
		"GMT-3:30",
		"local",
		"LOCAL",
		strings.Repeat("a", 65),
		"+01:60",
		"../UTC",
		"",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	ref := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	f.Fuzz(func(t *testing.T, raw string) {
		loc := ParseXtreamTimezone(raw)
		if loc == nil {
			return
		}
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "|") {
			trimmed = strings.TrimSpace(trimmed[1:])
		}
		if len(trimmed) > 64 {
			t.Fatalf("ParseXtreamTimezone(%q) accepted >64 char descriptor", raw)
		}
		if strings.EqualFold(trimmed, "local") {
			t.Fatalf("ParseXtreamTimezone(%q) accepted forbidden 'local'", raw)
		}
		_, off := ref.In(loc).Zone()
		if off < -14*3600 || off > 14*3600 {
			t.Fatalf("ParseXtreamTimezone(%q) produced out-of-range offset %d", raw, off)
		}
	})
}

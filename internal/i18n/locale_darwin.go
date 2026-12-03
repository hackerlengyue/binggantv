//go:build darwin

package i18n

import (
	"context"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type darwinLocaleCacheEntry struct {
	locale string
}

var (
	darwinLocaleCache        atomic.Pointer[darwinLocaleCacheEntry]
	darwinLocaleMu           sync.Mutex
	readDarwinSystemLocaleFn = readDarwinSystemLocale
)

// platformSystemLocale reads macOS user preferred language / locale directly from
// NSGlobalDomain so GUI launches (where LC_ALL and LANG are unset) honor System Settings.
func platformSystemLocale() string {
	if cached := darwinLocaleCache.Load(); cached != nil {
		return cached.locale
	}
	darwinLocaleMu.Lock()
	defer darwinLocaleMu.Unlock()
	if cached := darwinLocaleCache.Load(); cached != nil {
		return cached.locale
	}
	locale := readDarwinSystemLocaleFn()
	darwinLocaleCache.Store(&darwinLocaleCacheEntry{locale: locale})
	return locale
}

func invalidatePlatformLocaleCache() {
	darwinLocaleMu.Lock()
	darwinLocaleCache.Store(nil)
	darwinLocaleMu.Unlock()
}

func readDarwinSystemLocale() string {
	for _, key := range []string{"AppleLanguages", "AppleLocale"} {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		out, err := exec.CommandContext(ctx, "/usr/bin/defaults", "read", "-g", key).Output()
		cancel()
		if err != nil {
			continue
		}
		if tag := parseDarwinDefaultsLocale(string(out)); tag != "" {
			return tag
		}
	}
	return ""
}

func parseDarwinDefaultsLocale(raw string) string {
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		s := strings.TrimSpace(line)
		if s == "" || s == "(" || s == ")" {
			continue
		}
		s = strings.TrimSuffix(s, ",")
		s = strings.Trim(s, `"`)
		s = strings.TrimSpace(s)
		if s != "" {
			out = append(out, s)
		}
	}
	return strings.Join(out, ",")
}

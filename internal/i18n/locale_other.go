//go:build !darwin && !windows

package i18n

import (
	"os"
	"strings"
	"sync"
	"sync/atomic"
)

type unixLocaleCacheEntry struct {
	locale string
}

var (
	unixLocaleCache atomic.Pointer[unixLocaleCacheEntry]
	unixLocaleMu    sync.Mutex
)

// platformSystemLocale reads system locale config files on Linux/BSD when
// process locale environment variables are absent.
func platformSystemLocale() string {
	if cached := unixLocaleCache.Load(); cached != nil {
		return cached.locale
	}
	unixLocaleMu.Lock()
	defer unixLocaleMu.Unlock()
	if cached := unixLocaleCache.Load(); cached != nil {
		return cached.locale
	}
	var locale string
	for _, path := range []string{"/etc/locale.conf", "/etc/default/locale"} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if v := posixLocaleFromConfig(string(data)); v != "" {
			locale = v
			break
		}
	}
	unixLocaleCache.Store(&unixLocaleCacheEntry{locale: locale})
	return locale
}

func invalidatePlatformLocaleCache() {
	unixLocaleMu.Lock()
	unixLocaleCache.Store(nil)
	unixLocaleMu.Unlock()
}

func posixLocaleFromConfig(data string) string {
	values := make(map[string]string, 3)
	for line := range strings.SplitSeq(data, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch key = strings.TrimSpace(key); key {
		case "LC_ALL", "LC_MESSAGES", "LANG":
			values[key] = strings.TrimSpace(strings.Trim(strings.TrimSpace(value), `"'`))
		}
	}
	for _, key := range [...]string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if value := values[key]; value != "" {
			return value
		}
	}
	return ""
}

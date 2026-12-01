//go:build !darwin && !windows

package i18n

import (
	"os"
	"strings"
	"sync"
)

var (
	unixLocaleOnce sync.Once
	unixLocaleVal  string
)

// platformSystemLocale reads system locale config files on Linux/BSD when
// process locale environment variables are absent.
func platformSystemLocale() string {
	unixLocaleOnce.Do(func() {
		for _, path := range []string{"/etc/locale.conf", "/etc/default/locale"} {
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			if locale := posixLocaleFromConfig(string(data)); locale != "" {
				unixLocaleVal = locale
				return
			}
		}
	})
	return unixLocaleVal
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

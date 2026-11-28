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
			for _, line := range strings.Split(string(data), "\n") {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				k, v, ok := strings.Cut(line, "=")
				if !ok {
					continue
				}
				k = strings.TrimSpace(k)
				if k != "LC_ALL" && k != "LC_MESSAGES" && k != "LANG" {
					continue
				}
				v = strings.Trim(strings.TrimSpace(v), `"'`)
				if v != "" {
					unixLocaleVal = v
					return
				}
			}
		}
	})
	return unixLocaleVal
}

package model

import "time"

// BrowserHistoryEntry is one visited webpage recorded by the built-in sniffer browser.
// History is strictly device-local and intentionally excluded from v2 backups.
type BrowserHistoryEntry struct {
	ID         string    `json:"id"`
	URL        string    `json:"url"`
	Title      string    `json:"title"`
	Host       string    `json:"host"`
	VisitCount int       `json:"visitCount"`
	VisitedAt  time.Time `json:"visitedAt"`
}

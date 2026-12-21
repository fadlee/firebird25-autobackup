package engine

import (
	"os"
	"strconv"
	"time"
)

// DefaultHistoryDays is how long jobs, deliveries and audit rows are kept.
const DefaultHistoryDays = 90

// Housekeep deletes old history and leftover staging folders.
func (e *Engine) Housekeep() {
	days, err := strconv.Atoi(e.Store.Setting(SetHistoryDays, ""))
	if err != nil || days < 1 {
		days = DefaultHistoryDays
	}
	logs, err := e.Store.Housekeeping(e.Now().Add(-time.Duration(days) * 24 * time.Hour))
	if err != nil {
		e.Log.Printf("housekeeping: %v", err)
	}
	for _, l := range logs {
		os.Remove(l)
	}
	if unlock, err := e.tryLock(); err == nil {
		e.cleanStaging()
		unlock()
	}
}

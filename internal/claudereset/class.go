package claudereset

import "strings"

// ClassOf classifies a grant by the windows it clears: weekly when it restores
// the account-wide weekly window (optionally with the Fable window), fable when
// it restores the Fable window only. Any other window name is ignored:
// Anthropic adds names to a grant without notice (December 2026:
// seven_day_oauth_apps and seven_day_cowork), and a grant that also clears
// those still restores everything the decision counts on. A grant that restores
// neither window is unsupported. weekly and fable report which are cleared.
func ClassOf(clears []string) (class Class, weekly, fable bool) {
	for _, name := range clears {
		switch strings.TrimSpace(name) {
		case WindowWeekly:
			weekly = true
		case WindowFable:
			fable = true
		}
	}
	switch {
	case weekly:
		return ClassWeekly, weekly, fable
	case fable:
		return ClassFable, false, true
	}
	return ClassUnsupported, false, false
}

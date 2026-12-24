package programstatus

import "regexp"

var phaseID = regexp.MustCompile(`^phase/([a-zA-Z0-9_-]{1,32})/[a-f0-9]{16}$`)

// PhaseName returns the command name encoded by an agent phase marker.
func PhaseName(id string) string {
	if match := phaseID.FindStringSubmatch(id); match != nil {
		return match[1]
	}
	return ""
}

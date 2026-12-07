package spec

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
)

var (
	waitIDRE    = regexp.MustCompile(`\b(\d{3})\b`)
	waitRangeRE = regexp.MustCompile(`\b(\d{3}) (?:to|through|-) (\d{3})\b`)
)

// Settled reports whether a spec's status no longer blocks a later spec
// that names it.
func Settled(status string) bool {
	return status == "done" || status == "rejected" || status == "later"
}

// WaitsOn lists the lower ids s's body names whose specs are still to be
// built, as "NNN (status)".
func WaitsOn(s *Spec, specs []*Spec) []string {
	ids := map[int]bool{}
	for _, m := range waitRangeRE.FindAllStringSubmatch(s.Body, -1) {
		lo, _ := strconv.Atoi(m[1])
		hi, _ := strconv.Atoi(m[2])
		for i := lo; i <= hi && i-lo < 1000; i++ {
			ids[i] = true
		}
	}
	for _, m := range waitIDRE.FindAllStringSubmatch(s.Body, -1) {
		n, _ := strconv.Atoi(m[1])
		ids[n] = true
	}
	var waits []string
	for id := range ids {
		if id >= s.ID {
			continue
		}
		if dep, ok := Find(specs, id); ok && !Settled(dep.Status()) {
			waits = append(waits, fmt.Sprintf("%03d (%s)", id, dep.Status()))
		}
	}
	sort.Strings(waits)
	return waits
}

package current

import (
	"encoding/json"
	"strings"
)

func (d *Dashboard) tags(jobName string, tags []string) string {
	seen := make(map[string]bool)
	kept := make([]string, 0, 16)
	configured := d.options.JobTags[jobName]
	for _, source := range [][]string{configured, tags} {
		for _, tag := range source[:min(64, len(source))] {
			if len(kept) == 16 {
				break
			}
			if tag == "" || len(tag) > 120 || seen[tag] {
				continue
			}
			for _, prefix := range d.options.TagPrefixes {
				if prefix != "" && strings.HasPrefix(tag, prefix) {
					kept = append(kept, tag)
					seen[tag] = true
					break
				}
			}
		}
	}
	if len(kept) == 0 {
		return ""
	}
	result, _ := json.Marshal(kept)
	return string(result)
}

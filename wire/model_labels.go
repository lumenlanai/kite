package wire

import (
	"regexp"
	"strings"
)

var modelContextSuffix = regexp.MustCompile("(?i)\\[(\\d+[km])\\]$")
var claudeModelPattern = regexp.MustCompile("(?i)^(?:claude-)?(opus|sonnet|haiku|fable)(?:-(\\d+)(?:[-.](\\d+))?)?(?:-\\d{8})?$")

// ModelLabelOf returns the name for a concrete model value, using the reported catalog first.
func ModelLabelOf(vendor, model string, catalogLabels map[string]string) string {
	model = strings.TrimSpace(model)
	if label := catalogLabels[model]; label != "" {
		return label
	}
	if spec, ok := VendorSpecByName(vendor); ok && spec.ModelLabel != nil {
		return spec.ModelLabel(model)
	}
	return ""
}

func claudeModelLabel(value string) string {
	var suffix string
	if match := modelContextSuffix.FindStringSubmatch(value); match != nil {
		suffix = " " + strings.ToUpper(match[1])
		value = strings.TrimSuffix(value, match[0])
	}
	match := claudeModelPattern.FindStringSubmatch(value)
	if match == nil {
		return ""
	}
	family := strings.ToLower(match[1])
	label := strings.ToUpper(family[:1]) + family[1:]
	if match[2] != "" {
		label += " " + match[2]
		if match[3] != "" {
			label += "." + match[3]
		}
	}
	return label + suffix
}

package webview

import (
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v2"
)

const hidden = "(hidden)"

// visibleKeys are the settings whose value may leave the server. Everything
// else is shown as (hidden), so a setting added later stays hidden until it is
// listed here. The names of files and environment variables that hold a
// credential are visible, the credential itself is not.
var visibleKeys = keySet(`
	enabled targetName type interval scrapingInterval scrape_interval timeout
	scheme port path address addresses endpoint namespace matchNames addNodeLabel
	insecureSkipVerify serverName caFile certFile keyFile
	usernameFile passwordFile credentialsFile credentialsEnv
	source_labels separator target_label regex modulus replacement action
	failureThreshold multiplier maxConcurrency minimumInterval
	region regions agencyName stateFile initialLookback overlap maxCatchUp
`)

// visibleBelow lists settings with a common name that are only visible below
// certain settings: references to Kubernetes Secrets and label selectors.
var visibleBelow = map[string]map[string]bool{
	"key":      keySet(`username password credentialsSecret caSecret certSecret keySecret matchExpressions`),
	"name":     keySet(`username password credentialsSecret caSecret certSecret keySecret`),
	"operator": keySet(`matchExpressions`),
	"values":   keySet(`matchExpressions`),
}

// openMaps are settings whose own keys are free text and whose values are no
// secrets. closedMaps are free text too, but can carry credentials.
var (
	openMaps   = keySet(`matchLabels labels`)
	closedMaps = keySet(`params headers`)
)

func keySet(names string) map[string]bool {
	set := map[string]bool{}
	for _, name := range strings.Fields(names) {
		set[strings.ToLower(name)] = true
	}
	return set
}

var (
	// Settings that can hold a URL or a part of one.
	urlKeys     = keySet(`address addresses endpoint path`)
	urlUserinfo = regexp.MustCompile(`^(\s*[A-Za-z][A-Za-z0-9+.-]*://)?.*@`)
	// Settings that hold a name. A credential in the wrong place, for example
	// "type: Bearer <token>", does not look like one.
	nameKeys  = keySet(`type credentialsEnv`)
	plainName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// A credential also ends up in a key, when a space or the name is missing:
	// "{credentials:<token>}" or "{<token>}".
	settingName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,30}$`)
	paramName   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.\[\]-]{0,30}$`)
)

func renderScrapeConfig(cfg map[string]interface{}) (text string) {
	defer func() {
		if recover() != nil {
			text = "Failed to render the scrape configuration"
		}
	}()
	plain := map[interface{}]interface{}{}
	for k, v := range cfg {
		plain[k] = v
	}
	out, err := yaml.Marshal(redact(place{}, plain))
	if err != nil {
		return "Failed to render the scrape configuration"
	}
	return "# Scrape configuration in use, without comments.\n# " + hidden + " marks a value that is not sent to the web console.\n" + string(out)
}

// place is where a value stands in the configuration. The items of a list have
// the place of the list.
type place struct {
	parent, key  string // lower case
	open, closed bool   // in one of openMaps, anywhere below one of closedMaps
}

func (p place) below(key string) place {
	return place{
		parent: p.key,
		key:    strings.ToLower(key),
		open:   openMaps[p.key],
		closed: p.closed || closedMaps[p.key],
	}
}

func (p place) visible() bool {
	if p.closed {
		return false
	}
	return p.open || visibleKeys[p.key] || visibleBelow[p.key][p.parent]
}

// name returns how a key of the map at this place is shown.
func (p place) name(key string) string {
	if openMaps[p.key] || settingName.MatchString(key) || closedMaps[p.key] && paramName.MatchString(key) {
		return key
	}
	return hidden
}

func redact(p place, value interface{}) interface{} {
	switch v := value.(type) {
	case map[interface{}]interface{}:
		out := make(map[interface{}]interface{}, len(v))
		for k, child := range v {
			key := fmt.Sprint(k)
			out[p.name(key)] = redact(p.below(key), child)
		}
		return out
	case map[string]interface{}:
		out := make(map[interface{}]interface{}, len(v))
		for key, child := range v {
			out[p.name(key)] = redact(p.below(key), child)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(v))
		for i, child := range v {
			out[i] = redact(p, child)
		}
		return out
	case nil:
		return nil
	case string:
		if v == "" || !p.visible() {
			break
		}
		if urlKeys[p.key] {
			return hideQuery(urlUserinfo.ReplaceAllString(v, "${1}"+hidden+"@"))
		}
		if nameKeys[p.key] && !p.open && !plainName.MatchString(v) {
			return hidden
		}
		return v
	}
	if value == "" || p.visible() {
		return value
	}
	return hidden
}

// hideQuery hides what follows the first ?, ; or # except for the names of
// parameters.
func hideQuery(v string) string {
	i := strings.IndexAny(v, "?;#")
	if i < 0 {
		return v
	}
	parts := strings.FieldsFunc(v[i+1:], func(c rune) bool { return strings.ContainsRune("&;?#", c) })
	for j, part := range parts {
		// A token can end with =, only a name is followed by a value.
		if name, value, _ := strings.Cut(part, "="); strings.Trim(value, "=") != "" {
			parts[j] = name + "=" + hidden
		} else {
			parts[j] = hidden
		}
	}
	return v[:i+1] + strings.Join(parts, "&")
}

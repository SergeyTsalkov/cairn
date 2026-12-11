package alerts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// Body formats: how a custom body is sent and its placeholders escaped.
const (
	FormatJSON = "json" // application/json; values escaped for JSON strings
	FormatForm = "form" // application/x-www-form-urlencoded; values URL-encoded
	FormatText = "text" // text/plain; values as they are
)

var contentTypes = map[string]string{
	FormatJSON: "application/json",
	FormatForm: "application/x-www-form-urlencoded",
	FormatText: "text/plain; charset=utf-8",
}

// perMatchLimit is how many matches get their own post in one check.
const perMatchLimit = 10

// Placeholders, in the order the form lists them. The per-match ones refer
// to the match being posted, or the newest match when posting once per check.
var (
	CheckPlaceholders = []string{"search", "group", "query", "count", "from", "to", "url", "text", "messages"}
	MatchPlaceholders = []string{"message", "system", "program", "time", "severity", "facility", "source_ip"}
)

var known = func() map[string]bool {
	m := map[string]bool{}
	for _, p := range append(append([]string{}, CheckPlaceholders...), MatchPlaceholders...) {
		m[p] = true
	}
	return m
}()

// placeholderRe finds {{ name }}. Anything between the braces is taken as a
// name, so a typo is reported rather than sent as it is.
var placeholderRe = regexp.MustCompile(`\{\{(.*?)\}\}`)

// fill replaces placeholders with values, escaped for the format.
func fill(tmpl string, vals map[string]string, format string) string {
	return placeholderRe.ReplaceAllStringFunc(tmpl, func(m string) string {
		v := vals[strings.TrimSpace(m[2:len(m)-2])]
		switch format {
		case FormatJSON:
			return jsonEscape(v)
		case FormatForm:
			return url.QueryEscape(v)
		}
		return v
	})
}

// jsonEscape escapes s for use inside a JSON string, without the quotes.
func jsonEscape(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(s)
	out := strings.TrimSpace(b.String())
	return out[1 : len(out)-1]
}

// checkBody reports unknown placeholders, and a JSON body that isn't valid
// JSON once filled in (with awkward sample values: quotes, backslashes and
// line breaks).
func checkBody(body, format string) error {
	var unknown []string
	for _, m := range placeholderRe.FindAllStringSubmatch(body, -1) {
		if name := strings.TrimSpace(m[1]); !known[name] {
			unknown = append(unknown, "{{"+m[1]+"}}")
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return &InvalidError{fmt.Sprintf("Unknown placeholder %s in the body. The placeholders are listed under the box.", strings.Join(unknown, ", "))}
	}
	if format == FormatJSON && strings.TrimSpace(body) != "" { // empty: the standard payload
		sample := map[string]string{}
		for name := range known {
			sample[name] = `say "hi" \ back` + "\nslash"
		}
		var v any
		if err := json.Unmarshal([]byte(fill(body, sample, FormatJSON)), &v); err != nil {
			return &InvalidError{"The body isn't valid JSON: " + err.Error() + ". Put placeholders inside quotes, like \"text\": \"{{message}}\"; values are escaped for you."}
		}
	}
	return nil
}

// forbiddenHeaders are set by the HTTP client and can't be overridden.
var forbiddenHeaders = map[string]bool{
	"host": true, "content-length": true, "transfer-encoding": true, "connection": true,
	"te": true, "trailer": true, "upgrade": true, "keep-alive": true, "proxy-connection": true,
}

// headerName is an HTTP token.
var headerName = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

// parseHeaders reads "Name: value" lines; blank lines are skipped.
func parseHeaders(s string) ([][2]string, error) {
	var out [][2]string
	for i, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		name, value, ok := strings.Cut(line, ":")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		switch {
		case !ok || !headerName.MatchString(name):
			return nil, &InvalidError{fmt.Sprintf("Header line %d should look like Name: value.", i+1)}
		case forbiddenHeaders[strings.ToLower(name)]:
			return nil, &InvalidError{fmt.Sprintf("The %s header is set automatically and can't be changed.", name)}
		case strings.ContainsAny(value, "\r\x00"):
			return nil, &InvalidError{fmt.Sprintf("Header line %d contains a character headers can't hold.", i+1)}
		}
		out = append(out, [2]string{name, value})
	}
	return out, nil
}

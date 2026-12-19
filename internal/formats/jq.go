package formats

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/itchyny/gojq"
)

// ── jq integration ───────────────────────────────────────────────────
//
// Reads, mutations, assertions, shaping and request bodies are all jq
// expressions. jqRun evaluates one against a scope (jq's ".") with a set
// of $-variables (caller args + assigned vars + token built-ins). url(),
// topath(), todate(), todatetime(), toemail(), assert() and decrypt() are
// registered as jq functions so they compose in pipelines like any builtin.
//
// We parse and compile per call rather than caching compiled codes: decrypt
// needs the per-call service secret key (VirtualHooks), which is a runtime
// value a cached closure could not capture freshly. jq evaluation is cheap
// relative to the HTTP request or SQL statement a tool step exists to make.

// jqTimeout caps a single jq evaluation. jq is expressive enough to loop
// (range, recurse), so a bounded deadline keeps a bad or hostile query
// from hanging a tool call.
const jqTimeout = 5 * time.Second

// jqVars is the $-variable environment for a jq evaluation: caller args,
// assigned vars, and token built-ins (when the caller is authenticated),
// with omitted optional params filled as "" so a $name never errors
// mid-tool. names are sorted for a stable variable supply order.
//
// names carry the leading "$" (gojq's WithVariables expects "$x", not "x");
// values keys keep the bare name for lookups.
type jqVars struct {
	names  []string       // sorted, deduped, each "$prefixed"
	values map[string]any // bare name -> value
}

// jqRun evaluates a jq query against scope (.) with the given $-vars and
// returns its single result. An emitted jq error, or a second result
// (jq expressions that fan out — e.g. `.[]` without collecting — are a
// mistake in our single-value contexts), become a Go error. hooks
// supplies decrypt's per-service secret key.
func jqRun(query string, scope any, vars *jqVars, hooks *VirtualHooks) (any, error) {
	q, err := gojq.Parse(query)
	if err != nil {
		return nil, fmt.Errorf("jq: %w", err)
	}
	code, err := gojq.Compile(q,
		gojq.WithVariables(vars.names),
		gojq.WithFunction("url", 1, 1, jqURL),
		gojq.WithFunction("topath", 1, 1, jqTopath),
		gojq.WithFunction("todate", 1, 1, jqToDate),
		gojq.WithFunction("todatetime", 1, 1, jqToDatetime),
		gojq.WithFunction("toemail", 1, 1, jqToEmail),
		gojq.WithFunction("assert", 1, 2, jqAssert),
		gojq.WithFunction("decrypt", 1, 1, func(v any, args []any) any {
			return jqDecrypt(hooks, args)
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("jq: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), jqTimeout)
	defer cancel()
	vals := make([]any, len(vars.names))
	for i, n := range vars.names {
		vals[i] = vars.values[strings.TrimPrefix(n, "$")]
	}
	iter := code.RunWithContext(ctx, scope, vals...)

	v, ok := iter.Next()
	if !ok {
		return nil, fmt.Errorf("jq produced no output: %s", query)
	}
	if e, isErr := v.(error); isErr {
		return nil, jqErr(e)
	}
	if v2, ok2 := iter.Next(); ok2 {
		if e, isErr := v2.(error); isErr {
			return nil, jqErr(e)
		}
		return nil, fmt.Errorf("jq produced multiple outputs (wrap with [...] to collect): %s", query)
	}
	return v, nil
}

// jqErr trims gojq's framing for a cleaner, single "jq:" prefix.
func jqErr(e error) error {
	return fmt.Errorf("jq: %s", strings.TrimSpace(e.Error()))
}

// buildJQVars assembles the $-variable environment for a step: caller args
// (persisting across steps, unlike "." which each response replaces),
// assigned vars, and the authenticated token built-ins. Omitted optional
// params resolve to "" — the honest "not given" string for a template.
//
// token is present only when auth.Token is set, so a tool referencing
// $token without a logged-in caller fails with jq's "undefined $token"
// at compile time — the same gate the old resolver enforced.
func buildJQVars(args map[string]any, vars map[string]any, auth VirtualAuth, omittedOptionals map[string]bool) *jqVars {
	values := make(map[string]any, len(args)+len(vars)+4)
	for k, v := range args {
		values[k] = v
	}
	for k, v := range vars {
		values[k] = v
	}
	for name := range omittedOptionals {
		if _, ok := values[name]; !ok {
			values[name] = ""
		}
	}
	if auth.Token != "" {
		values["token"] = auth.Token
	}
	if auth.Email != "" {
		values["token_email"] = auth.Email
		values["token_sub"] = auth.Sub
		values["token_id"] = jqNormalize(auth.UserID)
	}
	bare := make([]string, 0, len(values))
	for n := range values {
		bare = append(bare, n)
	}
	sort.Strings(bare)
	names := make([]string, len(bare))
	for i, n := range bare {
		names[i] = "$" + n
	}
	return &jqVars{names: names, values: values}
}

// ── jq functions ─────────────────────────────────────────────────────

// jqURL is url(<url>): a parsed URL as a jq object. All fields are
// strings; absent parts are "" so the shape is stable:
//
//	scheme, host, hostname, port, path, query, fragment
//	user, password   (only when the URL carries userinfo)
//
// host is the authority — hostname plus :port when one is present — so
// url($x).host is the drop-in for the old host() and url($x).path for the
// old urlpath(). query is the raw query string ("a=1&b=2"), not a parsed
// object — it splices into derived URLs, and parsing it in jq is possible
// when a tool needs to. A string that isn't a URL parses leniently as a
// relative path (Go's url.Parse), same as the old pair: url("foo").path
// is "foo".
func jqURL(v any, args []any) any {
	u, err := url.Parse(jqToString(args[0]))
	if err != nil {
		return fmt.Errorf("url(): %w", err)
	}
	obj := map[string]any{
		"scheme":   u.Scheme,
		"host":     u.Host,
		"hostname": u.Hostname(),
		"port":     u.Port(),
		"path":     u.Path,
		"query":    u.RawQuery,
		"fragment": u.Fragment,
	}
	if u.User != nil {
		obj["user"] = u.User.Username()
		if pw, ok := u.User.Password(); ok {
			obj["password"] = pw
		}
	}
	return obj
}

// jqTopath is topath(<value>): a value whose slashes are structure, not
// content — the runtime counterpart of `$name is path` for values a script
// builds itself (assigned variables, fields read off a response), where no
// declaration exists to carry the mark. The wrapper (see pathTag) is an
// ordinary jq object, so the value keeps composing in pipelines; URL
// resolution unwraps it — raw in paths, escaped in queries.
func jqTopath(v any, args []any) any {
	return map[string]any{pathTag: valueText(args[0])}
}

// ── Checked values: dates, times, emails ────────────────────────────
//
// todate, todatetime and toemail turn unchecked strings into checked
// ones: each parses its value and hands back a canonical form (or the
// value itself, verified), or an error — which fails the tool, so a
// shaping block that runs them can only ever return checked data. Note
// jq's own todate (arity 0, `x | todate`) formats an epoch number; these
// take the value as an argument and parse it.

// dateLayouts are the formats todate/todatetime accept, tried in order.
// Zoneless strings parse as UTC; RFC 3339 keeps its zone (todatetime
// output is always UTC). Slash dates are month/day/year.
var dateLayouts = []string{
	time.RFC3339,          // 2026-01-02T15:04:05Z07:00
	"2006-01-02T15:04:05", // zoneless → UTC
	"2006-01-02 15:04:05",
	"2006-01-02",
	"2006-1-2",    // unpadded ISO
	"2006/1/2",    // slashed ISO
	time.RFC1123Z, // HTTP Date, numeric zone
	time.RFC1123,  // HTTP Date, zone abbreviation: one Go doesn't know
	//            // parses as UTC (a fabricated zero-offset zone), one
	//            // matching the server's local zone resolves locally —
	//            // machine-dependent, which is why real HTTP Dates (GMT,
	//            // per RFC 9110) and numeric zones are the tested shapes.
	"January 2, 2006",
	"Jan 2, 2006",
	"Jan 2 2006",
	"2 January 2006",
	"2 Jan 2006",
	"1/2/2006", // month/day/year — the one deliberate ambiguity
	"1/2/06",
}

// septRe folds the four-letter "Sept" onto the "Sep" Go's month layouts
// expect, wherever it stands as a word ("September" is untouched).
var septRe = regexp.MustCompile(`(?i)\bSept\b`)

// parseWhen parses a date-time value: a string through dateLayouts (after
// the Sept fold), or a number as epoch seconds — jq's own date builtins
// count in seconds, so numbers keep that convention.
func parseWhen(v any) (time.Time, error) {
	switch x := v.(type) {
	case string:
		s := septRe.ReplaceAllString(x, "Sep")
		for _, layout := range dateLayouts {
			if t, err := time.Parse(layout, s); err == nil {
				return t, nil
			}
		}
		return time.Time{}, fmt.Errorf("%q is not a recognized date (want ISO, RFC 3339, an HTTP Date, \"Jan 2, 2006\", or month/day/year)", x)
	case float64:
		return time.Unix(int64(x), 0).UTC(), nil
	case int:
		return time.Unix(int64(x), 0).UTC(), nil
	case int64:
		return time.Unix(x, 0).UTC(), nil
	default:
		return time.Time{}, fmt.Errorf("requires a string or an epoch number, got %T", v)
	}
}

// jqToDate is todate(<value>): the date as YYYY-MM-DD. A full timestamp
// yields its date as written (in the zone it carries, not UTC-converted).
func jqToDate(v any, args []any) any {
	t, err := parseWhen(args[0])
	if err != nil {
		return fmt.Errorf("todate(): %w", err)
	}
	return t.Format("2006-01-02")
}

// jqToDatetime is todatetime(<value>): RFC 3339, normalized to UTC — one
// canonical, sortable form regardless of what went in.
func jqToDatetime(v any, args []any) any {
	t, err := parseWhen(args[0])
	if err != nil {
		return fmt.Errorf("todatetime(): %w", err)
	}
	return t.UTC().Format(time.RFC3339)
}

// emailRe is the pragmatic RFC 5322 shape: one @, a dotted domain, no
// spaces — every real address satisfies it, garbage doesn't.
var emailRe = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+/=?^_`{|}~.-]+@[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?(?:\\.[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)+$")

// angleEmailRe pulls the bare address out of a "Name <addr>" wrapper.
var angleEmailRe = regexp.MustCompile(`^[^<>]*<([^<>]*)>`)

// jqToEmail is toemail(<value>): the address, checked. A "Name <addr>"
// wrapper yields the bare address; otherwise the input is returned
// unchanged — checked, not canonicalized.
func jqToEmail(v any, args []any) any {
	s, ok := args[0].(string)
	if !ok {
		return fmt.Errorf("toemail(): requires a string, got %T", args[0])
	}
	s = strings.TrimSpace(s)
	if m := angleEmailRe.FindStringSubmatch(s); m != nil {
		s = strings.TrimSpace(m[1])
	}
	if !emailRe.MatchString(s) {
		return fmt.Errorf("toemail(): %q is not an email address", s)
	}
	return s
}

// jqAssert is assert(cond; msg). It returns its input unchanged on
// success so a pipeline carries on (`. | assert(...) | ...`), and
// returns a Go error on failure — gojq surfaces that as an iteration
// error which jqRun reports. cond uses jq falsiness (only false and
// null fail); msg is optional and defaults to "assertion failed".
func jqAssert(v any, args []any) any {
	if jqTruthy(args[0]) {
		return v
	}
	msg := "assertion failed"
	if len(args) > 1 {
		if s, ok := args[1].(string); ok && s != "" {
			msg = s
		}
	}
	return fmt.Errorf("%s", msg)
}

// jqTruthy reports whether v is truthy in jq: everything except false
// and null is truthy (0 and "" are truthy, unlike most languages).
func jqTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	default:
		return true
	}
}

// jqDecrypt is decrypt(<sealed>): opens a value this service sealed.
// The secret key is per-service and per-call (VirtualHooks.Open); a nil
// hook means this server can't open anything, which the old resolver
// reported with the same message.
func jqDecrypt(hooks *VirtualHooks, args []any) any {
	s, ok := args[0].(string)
	if !ok {
		return fmt.Errorf("decrypt(): requires a string, got %T", args[0])
	}
	if hooks == nil || hooks.Open == nil {
		return fmt.Errorf("decrypt(): this server has no secret key for the service")
	}
	plain, err := hooks.Open(s)
	if err != nil {
		// Never echo the argument: it's either ciphertext or something
		// that was meant to be.
		return fmt.Errorf("decrypt(): value was not encrypted by this service")
	}
	return plain
}

// jqNormalize converts integer types gojq's encoder rejects (int64,
// uint64, and the sized variants) into int or float64, recursively through
// maps and slices. gojq accepts int64 as a *passthrough* input but panics
// the moment one reaches an encoder (tostring, @base64, @json, sorting,
// arithmetic that re-emits). SQL results and token_id carry int64, so
// anything bound for jq is normalized first. json.Unmarshal's float64
// and gojq's own int/float64/*big.Int/json.Number pass through untouched.
// Maps and slices are mutated in place: callers only pass trees they own
// (a freshly-built SQL result, a freshly-parsed HTTP body, the var set).
func jqNormalize(v any) any {
	switch x := v.(type) {
	case int64:
		return int(x)
	case uint64:
		if x <= uint64(math.MaxInt64) {
			return int(x)
		}
		return float64(x)
	case int32:
		return int(x)
	case uint32:
		return int(x)
	case int:
		return v
	case []any:
		for i, e := range x {
			x[i] = jqNormalize(e)
		}
		return x
	case map[string]any:
		for k, e := range x {
			x[k] = jqNormalize(e)
		}
		return x
	default:
		return v
	}
}

// jqToString coerces a jq value to a string for URL parsing, rendered the
// same way a $var is in a URL template (see valueText). A non-string input
// to url() is almost certainly a mistake, but we stay lenient.
func jqToString(v any) string {
	return valueText(v)
}

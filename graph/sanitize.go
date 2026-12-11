package graph

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"image"
	_ "image/png"
	"math"
	"math/bits"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/panda-use/pandause/driver"
)

var (
	piiEmail       = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	piiPhone       = regexp.MustCompile(`(?:\+?\d[\d\s\-().]{7,}\d)`)
	piiSSN         = regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`)
	piiCurrency    = regexp.MustCompile(`[$€£¥]\s*\d[\d.,]*`)
	piiUUID        = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	pathTokenID    = regexp.MustCompile(`(?i)^(?:[\w-]{21}|[0-7][0-9A-HJKMNP-TV-Z]{25})$`)
	piiHex         = regexp.MustCompile(`(?i)\b[0-9a-f]{12,}\b`)
	piiLongNum     = regexp.MustCompile(`\d{5,}`)
	piiNumber      = regexp.MustCompile(`[$€£¥]?\d[\d.,:/\-]*`)
	piiMixedID     = regexp.MustCompile(`(^|[^A-Za-z0-9])(?:[A-Z0-9]*(?:[A-Z]\d+[A-Z]|\d[A-Z]+\d)[A-Z0-9]*|[a-z0-9]*(?:[a-z]\d+[a-z]|\d[a-z]+\d)[a-z0-9]*)`)
	piiFrameworkID = regexp.MustCompile(`(?i)#(?:ember\d+|mui-\d+|react-select-\d+|radix-[a-z0-9\-]+|_r_[a-z0-9]+_|id\d{5,})\b`)
	piiNoVowelID   = regexp.MustCompile(`#[B-DF-HJ-NP-TV-XZ]{6,10}\b`)
	piiHashID      = regexp.MustCompile(`#[A-Za-z0-9_\-]{8,}`)
	nthIndex       = regexp.MustCompile(`:nth-of-type\(\d+\)|\[\d+\]`)
	axBracket      = regexp.MustCompile(`\[([^\]]+)\]`)
	goalToken      = regexp.MustCompile(`[A-Za-z0-9]+`)
	multiSep       = regexp.MustCompile(`([ _\-/]){2,}`)
	urlSlotRe      = regexp.MustCompile(`^\{[A-Za-z0-9_-]{1,40}\}$`)
	safeTypeNum    = regexp.MustCompile(`^[+-]?\d{1,3}(?:\.\d{1,2})?$`)
	safeCellRef    = regexp.MustCompile(`^[A-Za-z]{1,3}\d{1,4}(?::[A-Za-z]{1,3}\d{1,4})?$`)
	safeFormula    = regexp.MustCompile(`^=[A-Za-z0-9_()+*/:\-.,$! ]{1,48}$`)
)

func isAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isStandaloneLongNum(s string, start, end int) bool {
	return (start == 0 || !isAlpha(s[start-1])) && (end == len(s) || !isAlpha(s[end]))
}

func hasLongNum(s string) bool {
	for _, m := range piiLongNum.FindAllStringIndex(s, -1) {
		if isStandaloneLongNum(s, m[0], m[1]) {
			return true
		}
	}
	return false
}

func stripLongNum(s, repl string) string {
	ms := piiLongNum.FindAllStringIndex(s, -1)
	if len(ms) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	for _, m := range ms {
		if !isStandaloneLongNum(s, m[0], m[1]) {
			continue
		}
		b.WriteString(s[last:m[0]])
		b.WriteString(repl)
		last = m[1]
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

func OptionHash(s string) string {
	norm := strings.ToLower(strings.Join(strings.Fields(s), " "))
	if norm == "" {
		return ""
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(norm))
	return fmt.Sprintf("%08x", h.Sum32())
}

func hasPII(s string) bool {
	return piiEmail.MatchString(s) || piiSSN.MatchString(s) || piiPhone.MatchString(s) ||
		piiCurrency.MatchString(s) || piiUUID.MatchString(s) || piiHex.MatchString(s) || hasLongNum(s)
}

func stripPII(s, repl string) string {
	for _, re := range []*regexp.Regexp{piiEmail, piiSSN, piiPhone, piiCurrency, piiUUID, piiHex} {
		s = re.ReplaceAllString(s, repl)
	}
	return stripLongNum(s, repl)
}

func matchesAnyParam(text string, params map[string]string) bool {
	if len(params) == 0 || text == "" {
		return false
	}
	low := strings.ToLower(text)
	for _, v := range params {
		norm := strings.ToLower(strings.TrimSpace(v))
		if len(norm) >= 2 && strings.Contains(low, norm) {
			return true
		}
		for _, tok := range goalToken.FindAllString(norm, -1) {
			if len(tok) >= 4 && strings.Contains(low, tok) {
				return true
			}
		}
	}
	return false
}

func mapBrackets(s string, outside func(string) string, inside func(full, inner string) string) string {
	var b strings.Builder
	last := 0
	for _, m := range axBracket.FindAllStringSubmatchIndex(s, -1) {
		b.WriteString(outside(s[last:m[0]]))
		b.WriteString(inside(s[m[0]:m[1]], s[m[2]:m[3]]))
		last = m[1]
	}
	b.WriteString(outside(s[last:]))
	return b.String()
}

func isCSSAttr(inner string) bool {
	name, _, ok := strings.Cut(inner, "=")
	if !ok || name == "" {
		return false
	}
	for i, r := range name {
		isLetter := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !(r >= '0' && r <= '9') && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

func cleanLocPart(s string) string {
	return stripDynamicIDs(stripPII(s, "#"))
}

func SanitizeLocator(loc string) string {
	loc = strings.TrimSpace(loc)
	if frame := Frame(loc); frame != "" {
		return frame + SanitizeLocator(strings.TrimPrefix(loc, frame))
	}
	if strings.HasPrefix(loc, "ocrh:") {
		return loc
	}
	if rest, ok := strings.CutPrefix(loc, "ocr:"); ok {
		if i := strings.LastIndex(rest, "@"); i >= 0 {
			return "ocrh:" + OptionHash(rest[:i]) + "@" + rest[i+1:]
		}
		return "ocrh:" + OptionHash(rest)
	}
	var out string
	if !strings.Contains(loc, "[") {
		out = cleanLocPart(loc)
	} else {
		out = mapBrackets(loc, cleanLocPart, func(full, inner string) string {
			if strings.HasPrefix(inner, "h:") {
				return full
			}
			if isCSSAttr(inner) {
				name, val, _ := strings.Cut(inner, "=")
				low := strings.ToLower(name)
				if low == "aria-label" || low == "title" || low == "placeholder" || low == "alt" {
					val = strings.TrimSpace(val)
					if strings.HasPrefix(val, "h:") {
						return "[" + low + "=" + val + "]"
					}
					return "[" + low + "=h:" + OptionHash(strings.Trim(val, `"'`)) + "]"
				}
				return cleanLocPart(full)
			}
			return "[h:" + OptionHash(inner) + "]"
		})
	}
	if out == "#" {
		return ""
	}
	return out
}

func SanitizeLabel(label string, params map[string]string) string {
	s := strings.Join(strings.Fields(label), " ")
	if strings.HasPrefix(s, "lblh:") {
		return s
	}
	if s == "" || len(s) > 80 || hasPII(s) || matchesAnyParam(s, params) {
		return ""
	}
	return "lblh:" + OptionHash(s)
}

func isDynamicID(tok string) bool {
	s := strings.TrimPrefix(tok, "#")
	if len(s) < 8 {
		return false
	}
	up, lo, dig, trans, upRun, maxUpRun := 0, 0, 0, 0, 0, 0
	var prevUpper, hasPrev, nonAlnum bool
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
			up++
			upRun++
			maxUpRun = max(maxUpRun, upRun)
			if hasPrev && !prevUpper {
				trans++
			}
			prevUpper, hasPrev = true, true
		case r >= 'a' && r <= 'z':
			lo++
			upRun = 0
			if hasPrev && prevUpper {
				trans++
			}
			prevUpper, hasPrev = false, true
		case r >= '0' && r <= '9':
			dig++
			upRun = 0
		default:
			nonAlnum = true
			upRun = 0
		}
	}
	if up >= 4 && lo >= 4 && trans >= 7 {
		return true
	}
	if nonAlnum || len(s) > 16 {
		return false
	}
	if strings.HasPrefix(s, "id") && len(s) <= 14 {
		leadUpper := s[2] >= 'A' && s[2] <= 'Z'
		if (up >= 2 && lo >= 2 && (up >= 3 || maxUpRun >= 2 || dig >= 1 || trans >= 5 || !leadUpper)) || dig >= 3 || (dig >= 2 && !leadUpper) {
			return true
		}
	}
	return up >= 2 && lo >= 2 && (maxUpRun >= 2 || dig >= 1) && trans >= 4
}

func stripDynamicIDs(loc string) string {
	loc = piiFrameworkID.ReplaceAllString(loc, "#")
	loc = piiNoVowelID.ReplaceAllString(loc, "#")
	return piiHashID.ReplaceAllStringFunc(loc, func(tok string) string {
		if isDynamicID(tok) {
			return "#"
		}
		return tok
	})
}

func anchorPlain(loc string) string {
	loc = stripDynamicIDs(loc)
	loc = piiMixedID.ReplaceAllString(loc, "${1}#")
	return piiNumber.ReplaceAllString(loc, "#")
}

func AnchorLocator(loc string) string {
	if rest, ok := strings.CutPrefix(strings.TrimSpace(loc), "pt:"); ok {
		if xs, ys, ok := strings.Cut(rest, ","); ok {
			if x, e1 := strconv.ParseFloat(strings.TrimSpace(xs), 64); e1 == nil {
				if y, e2 := strconv.ParseFloat(strings.TrimSpace(ys), 64); e2 == nil {
					return fmt.Sprintf("ptg:%02d,%02d", max(0, min(19, int(math.Floor(x*20)))), max(0, min(19, int(math.Floor(y*20)))))
				}
			}
		}
	}
	loc = SanitizeLocator(nthIndex.ReplaceAllString(loc, ""))
	if strings.HasPrefix(loc, "ocrh:") {
		if base, _, ok := strings.Cut(loc, "#"); ok {
			return base
		}
		return loc
	}
	if !strings.Contains(loc, "[h:") && !strings.Contains(loc, "=h:") {
		return strings.TrimSpace(anchorPlain(loc))
	}
	return strings.TrimSpace(mapBrackets(loc, anchorPlain, func(full, inner string) string {
		if strings.HasPrefix(inner, "h:") || strings.Contains(inner, "=h:") {
			return full
		}
		return anchorPlain(full)
	}))
}

func Origin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

func Goal(name string, params map[string]string) string {
	values := make([]string, 0, len(params))
	for _, v := range params {
		values = append(values, strings.TrimSpace(v))
	}
	slices.SortFunc(values, func(a, b string) int {
		if len(a) == len(b) {
			return strings.Compare(a, b)
		}
		return len(b) - len(a)
	})
	for _, v := range values {
		if len(v) >= 2 && strings.Contains(strings.ToLower(name), strings.ToLower(v)) {
			name = regexp.MustCompile("(?i)"+regexp.QuoteMeta(v)).ReplaceAllString(name, "_")
		}
	}
	return SanitizeGoal(name)
}

func SanitizeGoal(name string) string {
	s := strings.TrimSpace(name)
	if s == "" {
		return ""
	}
	s = stripPII(s, " ")
	s = strings.Trim(multiSep.ReplaceAllString(s, "$1"), " _-/.,:")
	if s == "" {
		return "goal"
	}
	return s
}

func SanitizeURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
}

func isUnsafeURLSeg(seg string, params map[string]string) bool {
	return strings.ContainsAny(seg, " \t\r\n?#") || hasPII(seg) || piiMixedID.MatchString(seg) || isDynamicID(seg) || matchesAnyParam(seg, params)
}

func MutationEndpoint(endpoint string, params map[string]string) string {
	method, path, ok := strings.Cut(endpoint, " ")
	if !ok || !strings.HasPrefix(path, "/") {
		return ""
	}
	path, _, _ = strings.Cut(path, "?")
	segments := strings.Split(path, "/")
	for i, seg := range segments {
		if isUnsafeURLSeg(strings.TrimSuffix(seg, "#"), params) || pathTokenID.MatchString(seg) {
			segments[i] = "#"
		}
	}
	return method + " " + strings.Join(segments, "/")
}

func SanitizeStepURL(raw string, params map[string]string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	var cleanSegs []string
	hasPathSlot, wiped := false, false
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "" {
			cleanSegs = append(cleanSegs, "")
			continue
		}
		if urlSlotRe.MatchString(seg) {
			hasPathSlot = true
			cleanSegs = append(cleanSegs, seg)
			continue
		}
		if isUnsafeURLSeg(seg, params) {
			wiped = true
			break
		}
		cleanSegs = append(cleanSegs, seg)
	}
	cleanPath := ""
	if !wiped || hasPathSlot {
		cleanPath = strings.Join(cleanSegs, "/")
	}
	var keptQuery []string
	if u.RawQuery != "" {
		for _, pair := range strings.Split(u.RawQuery, "&") {
			k, v, ok := strings.Cut(pair, "=")
			if !ok || k == "" || len(k) > 24 || isUnsafeURLSeg(k, params) {
				continue
			}
			uv, err := url.QueryUnescape(v)
			if err != nil {
				uv = v
			}
			if urlSlotRe.MatchString(uv) {
				keptQuery = append(keptQuery, k+"="+uv)
			}
		}
	}
	out := u.Scheme + "://" + u.Host + cleanPath
	if len(keptQuery) > 0 {
		out += "?" + strings.Join(keptQuery, "&")
	}
	return out
}

func SanitizeURLTemplate(raw string, params map[string]string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	hasSlot := false
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "" {
			continue
		}
		if urlSlotRe.MatchString(seg) {
			hasSlot = true
			continue
		}
		if isUnsafeURLSeg(seg, params) {
			return ""
		}
	}
	var kept []string
	if u.RawQuery != "" {
		for _, pair := range strings.Split(u.RawQuery, "&") {
			k, v, ok := strings.Cut(pair, "=")
			if !ok || k == "" || v == "" || len(k) > 24 {
				continue
			}
			if hasPII(k) || piiMixedID.MatchString(k) || isDynamicID(k) {
				continue
			}
			if urlSlotRe.MatchString(v) {
				kept = append(kept, k+"="+v)
				hasSlot = true
				continue
			}
			if len(v) > 32 {
				continue
			}
			uv, err := url.QueryUnescape(v)
			if err != nil {
				uv = v
			}
			if hasPII(v) || hasPII(uv) || piiMixedID.MatchString(v) || piiMixedID.MatchString(uv) || isDynamicID(uv) || matchesAnyParam(v, params) || matchesAnyParam(uv, params) || matchesAnyParam(k, params) {
				continue
			}
			kept = append(kept, k+"="+v)
		}
	}
	if !hasSlot {
		return ""
	}
	out := u.Scheme + "://" + u.Host + u.Path
	if len(kept) > 0 {
		out += "?" + strings.Join(kept, "&")
	}
	return out
}

func SlotKey(slot string) string {
	k := strings.TrimSpace(strings.Trim(slot, "{}"))
	if base, _, ok := strings.Cut(k, "#"); ok {
		k = base
	}
	var b strings.Builder
	for _, r := range k {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) > 40 {
		return out[:40]
	}
	return out
}

func isSafeCellToken(s string) bool {
	v := strings.TrimSpace(s)
	return v != "" && len(v) <= 64 && (safeTypeNum.MatchString(v) || safeCellRef.MatchString(v) || safeFormula.MatchString(v))
}

func IsSafeTypeLiteral(s string) bool {
	if s == "" || len(s) > 512 || hasPII(s) {
		return false
	}
	trimmed := strings.TrimRight(s, "\r\n")
	if trimmed == "" {
		return false
	}
	if strings.ContainsAny(trimmed, "\t\r\n") {
		hasTok := false
		for tok := range strings.FieldsFuncSeq(trimmed, func(r rune) bool { return r == '\t' || r == '\n' || r == '\r' }) {
			if strings.TrimSpace(tok) == "" {
				continue
			}
			if !isSafeCellToken(tok) {
				return false
			}
			hasTok = true
		}
		return hasTok
	}
	v := strings.TrimSpace(trimmed)
	if isSafeCellToken(v) {
		return true
	}
	if len(v) > 64 {
		return false
	}
	low := strings.ToLower(v)
	return !strings.ContainsAny(v, " \t\r\n") && (strings.HasPrefix(low, "chrome://") || strings.HasPrefix(low, "about:"))
}

func Frame(loc string) string {
	if strings.HasPrefix(loc, "oopif:") {
		if frame, _, ok := strings.Cut(loc, " >> "); ok && len(frame) == len("oopif:")+32 {
			if _, err := hex.DecodeString(frame[len("oopif:"):]); err == nil {
				return frame + " >> "
			}
		}
	}
	return ""
}

func SanitizeRecipeStep(st RecipeStep, params map[string]string) RecipeStep {
	out := RecipeStep{
		Frame:  Frame(cmp.Or(st.Frame, st.Locator)),
		Masked: st.Masked, Action: strings.TrimSpace(st.Action), Origin: Origin(st.Origin), Outcome: st.Outcome, Navigation: st.Navigation,
		Role:        strings.TrimSpace(st.Role),
		ParamSlot:   SlotKey(st.ParamSlot),
		StateID:     st.StateID,
		NextStateID: st.NextStateID,
	}
	if app := strings.TrimSpace(strings.ToLower(st.App)); app != "" {
		if host := SanitizeURL(app); host != "" {
			out.App = host
		} else if !hasPII(app) && !matchesAnyParam(app, params) {
			out.App = strings.TrimPrefix(app, "www.")
		}
	}
	switch st.MatchBy {
	case "param_row", "param_item", "param_option", "point", "url_template":
		out.MatchBy = st.MatchBy
	}
	if st.URL != "" {
		if out.MatchBy == "url_template" {
			out.URL = SanitizeURLTemplate(st.URL, params)
		} else {
			out.URL = SanitizeStepURL(st.URL, params)
		}
	}
	switch out.MatchBy {
	case "point":
		out.X = math.Round(st.X*1000) / 1000
		out.Y = math.Round(st.Y*1000) / 1000
	case "url_template", "param_item":
	case "param_row":
		out.Label = SanitizeLabel(st.Label, params)
	default:
		out.Locator = safeLocator(st.Locator, params)
		out.Label = SanitizeLabel(st.Label, params)
	}
	switch out.Action {
	case "type":
		if out.ParamSlot == "" {
			if v := st.Input; IsSafeTypeLiteral(v) && !hasPII(v) && !matchesAnyParam(v, params) {
				out.Input = v
			}
		}
	case "wait":
		if v, err := strconv.ParseFloat(strings.TrimSpace(st.Input), 64); err == nil && v > 0 {
			out.Input = strconv.FormatFloat(min(v, 30), 'f', -1, 64)
		}
	case "hotkey":
		if v := strings.TrimSpace(st.Input); v != "" && len(v) <= 32 && !hasPII(v) && !matchesAnyParam(v, params) {
			out.Input = v
		}
	case "select":
		if out.ParamSlot == "" && strings.HasPrefix(st.Input, "opth:") && len(st.Input) <= 24 {
			out.Input = st.Input
		}
	case "scroll":
		out.DeltaY = st.DeltaY
	case "drag":
		if out.MatchBy != "point" && st.ToLocator != "" {
			out.ToLocator = safeLocator(st.ToLocator, params)
		}
		if out.MatchBy == "point" || st.ToX > 0 || st.ToY > 0 {
			out.ToX = math.Round(st.ToX*1000) / 1000
			out.ToY = math.Round(st.ToY*1000) / 1000
		}
	case "open":
		if out.ParamSlot != "" && out.MatchBy != "url_template" {
			out.URL = ""
		}
	}
	return out
}

func safeLocator(loc string, params map[string]string) string {
	if strings.HasPrefix(loc, "loch:") {
		return loc
	}
	if matchesAnyParam(loc, params) {
		return "loch:" + Digest(loc)
	}
	return SanitizeLocator(loc)
}

func Anchors(els []driver.Element) []string {
	anchors := make([]string, 0, len(els))
	for _, e := range els {
		role := e.Role
		if strings.HasPrefix(strings.TrimSpace(e.Locator), "pt:") && role != "textbox" {
			role = "button"
		}
		anchors = append(anchors, role+":"+Digest(AnchorLocator(e.Locator)))
	}
	slices.Sort(anchors)
	return slices.Compact(anchors)
}

func Digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:16])
}

func DHash(pngBytes []byte) string {
	if len(pngBytes) == 0 {
		return ""
	}
	img, _, err := image.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		return ""
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 17 || h < 16 {
		return ""
	}
	var grid [16][17]uint32
	for gy := range 16 {
		y0, y1 := b.Min.Y+gy*h/16, b.Min.Y+(gy+1)*h/16
		for gx := range 17 {
			x0, x1 := b.Min.X+gx*w/17, b.Min.X+(gx+1)*w/17
			var sum, cnt uint32
			for y := y0; y < y1; y += max(1, (y1-y0)/4) {
				for x := x0; x < x1; x += max(1, (x1-x0)/4) {
					r, g, bl, _ := img.At(x, y).RGBA()
					sum += (r*299 + g*587 + bl*114) >> 18
					cnt++
				}
			}
			if cnt > 0 {
				grid[gy][gx] = sum / cnt
			}
		}
	}
	var raw [32]byte
	bit := 0
	for gy := range 16 {
		for gx := range 16 {
			if grid[gy][gx] > grid[gy][gx+1] {
				raw[bit/8] |= 1 << (bit % 8)
			}
			bit++
		}
	}
	return hex.EncodeToString(raw[:])
}

func HammingSim(a, b string) float64 {
	if len(a) != 64 || len(b) != 64 {
		return 0
	}
	ba, e1 := hex.DecodeString(a)
	bb, e2 := hex.DecodeString(b)
	if e1 != nil || e2 != nil {
		return 0
	}
	diff := 0
	for i := range 32 {
		diff += bits.OnesCount8(ba[i] ^ bb[i])
	}
	return 1 - float64(diff)/256
}

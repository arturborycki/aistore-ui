package source

import (
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow/decimal128"
)

// ---------------------------------------------------------------- dates and times

// isoTime is a parsed ISO 8601 date or date-time.
type isoTime struct {
	days       int64 // since 1970-01-01
	secOfDay   int64
	nanos      int64 // fraction of the second
	fracDigits int
	hasTime    bool
	hasOffset  bool
	offsetSec  int64
}

func digitsAt(s string, i, n int) (int64, bool) {
	if i+n > len(s) {
		return 0, false
	}
	var v int64
	for _, c := range []byte(s[i : i+n]) {
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int64(c-'0')
	}
	return v, true
}

func isLeap(y int64) bool { return y%4 == 0 && (y%100 != 0 || y%400 == 0) }

func daysIn(y, m int64) int64 {
	switch m {
	case 2:
		if isLeap(y) {
			return 29
		}
		return 28
	case 4, 6, 9, 11:
		return 30
	}
	return 31
}

// daysFromCivil converts a proleptic Gregorian date to days since the epoch.
func daysFromCivil(y, m, d int64) int64 {
	if m <= 2 {
		y--
	}
	era := y
	if era < 0 {
		era -= 399
	}
	era /= 400
	yoe := y - era*400
	mp := (m + 9) % 12
	doy := (153*mp+2)/5 + d - 1
	doe := yoe*365 + yoe/4 - yoe/100 + doy
	return era*146097 + doe - 719468
}

// parseISODate parses YYYY-MM-DD at the start of s; it returns the days and
// the remaining text.
func parseISODate(s string) (int64, string, bool) {
	if len(s) < 10 || s[4] != '-' || s[7] != '-' {
		return 0, "", false
	}
	y, ok1 := digitsAt(s, 0, 4)
	m, ok2 := digitsAt(s, 5, 2)
	d, ok3 := digitsAt(s, 8, 2)
	if !ok1 || !ok2 || !ok3 || m < 1 || m > 12 || d < 1 || d > daysIn(y, m) {
		return 0, "", false
	}
	return daysFromCivil(y, m, d), s[10:], true
}

// parseClock parses HH:MM[:SS[.fffffffff]] at the start of s.
func parseClock(s string) (sec, nanos int64, digits int, rest string, ok bool) {
	if len(s) < 5 || s[2] != ':' {
		return 0, 0, 0, "", false
	}
	h, ok1 := digitsAt(s, 0, 2)
	mi, ok2 := digitsAt(s, 3, 2)
	if !ok1 || !ok2 || h > 23 || mi > 59 {
		return 0, 0, 0, "", false
	}
	sec = h*3600 + mi*60
	s = s[5:]
	if len(s) >= 3 && s[0] == ':' {
		se, ok := digitsAt(s, 1, 2)
		if !ok || se > 59 {
			return 0, 0, 0, "", false
		}
		sec += se
		s = s[3:]
		if len(s) >= 2 && (s[0] == '.' || s[0] == ',') {
			i := 1
			for i < len(s) && s[i] >= '0' && s[i] <= '9' {
				if i <= 9 {
					nanos = nanos*10 + int64(s[i]-'0')
				}
				i++
			}
			digits = i - 1
			if digits == 0 || digits > 9 {
				return 0, 0, 0, "", false
			}
			for k := digits; k < 9; k++ {
				nanos *= 10
			}
			s = s[i:]
		}
	}
	return sec, nanos, digits, s, true
}

// parseISO parses an ISO 8601 date, or a date-time with "T" or a space,
// optional seconds and fraction (up to 9 digits) and an optional "Z" or
// ±HH[:MM] offset.
func parseISO(s string) (isoTime, bool) {
	var t isoTime
	days, rest, ok := parseISODate(s)
	if !ok {
		return t, false
	}
	t.days = days
	if rest == "" {
		return t, true
	}
	if rest[0] != 'T' && rest[0] != ' ' && rest[0] != 't' {
		return t, false
	}
	t.hasTime = true
	t.secOfDay, t.nanos, t.fracDigits, rest, ok = parseClock(rest[1:])
	if !ok {
		return t, false
	}
	switch {
	case rest == "":
		return t, true
	case rest == "Z" || rest == "z":
		t.hasOffset = true
		return t, true
	case rest[0] == '+' || rest[0] == '-':
		h, ok := digitsAt(rest, 1, 2)
		if !ok || h > 18 {
			return t, false
		}
		var m int64
		switch len(rest) {
		case 3:
		case 5:
			m, ok = digitsAt(rest, 3, 2)
		case 6:
			ok = rest[3] == ':'
			if ok {
				m, ok = digitsAt(rest, 4, 2)
			}
		default:
			ok = false
		}
		if !ok || m > 59 {
			return t, false
		}
		t.hasOffset = true
		t.offsetSec = h*3600 + m*60
		if rest[0] == '-' {
			t.offsetSec = -t.offsetSec
		}
		return t, true
	}
	return t, false
}

func (t isoTime) epochSeconds() int64 { return t.days*86400 + t.secOfDay - t.offsetSec }

// micros returns microseconds since the epoch, truncating sub-microsecond
// digits (a v1/v2 table cannot store them; Infer warns about it).
func (t isoTime) micros() int64 { return t.epochSeconds()*1_000_000 + t.nanos/1000 }

// nanosSinceEpoch fails outside the int64 nanosecond range (1677-2262).
func (t isoTime) nanosSinceEpoch() (int64, bool) {
	sec := t.epochSeconds()
	if sec > math.MaxInt64/1_000_000_000-1 || sec < math.MinInt64/1_000_000_000+1 {
		return 0, false
	}
	return sec*1_000_000_000 + t.nanos, true
}

// fromTime converts a time.Time from a user layout.
func fromTime(tm time.Time, withOffset bool) isoTime {
	sec := tm.Unix()
	days := sec / 86400
	if sec%86400 < 0 {
		days--
	}
	t := isoTime{days: days, secOfDay: sec - days*86400, nanos: int64(tm.Nanosecond()),
		hasTime: true, hasOffset: withOffset}
	if t.nanos%1000 != 0 {
		t.fracDigits = 9
	} else if t.nanos != 0 {
		t.fracDigits = 6
	}
	return t
}

// parseDateText parses a date with the user's layout or ISO 8601.
func parseDateText(s, layout string) (int64, bool) {
	if layout != "" {
		tm, err := time.Parse(layout, s)
		if err != nil {
			return 0, false
		}
		return fromTime(tm, false).days, true
	}
	d, rest, ok := parseISODate(s)
	return d, ok && rest == ""
}

// parseTimestampText parses a timestamp with the user's layout or ISO 8601
// (a bare date is midnight).
func parseTimestampText(s string, cfg *csvConfig) (isoTime, bool) {
	if cfg != nil && cfg.tsFormat != "" {
		tm, err := time.Parse(cfg.tsFormat, s)
		if err != nil {
			return isoTime{}, false
		}
		return fromTime(tm, cfg.tsFormatHasZone), true
	}
	return parseISO(s)
}

// parseTimeOfDay parses HH:MM[:SS[.f]] into microseconds since midnight.
func parseTimeOfDay(s string) (int64, bool) {
	sec, nanos, _, rest, ok := parseClock(s)
	if !ok || rest != "" {
		return 0, false
	}
	return sec*1_000_000 + nanos/1000, true
}

// ---------------------------------------------------------------- numbers

type numKind int

const (
	numNone    numKind = iota
	numInt             // fits int64
	numDecimal         // plain digits with an optional fraction, maybe beyond int64
	numFloat           // anything else strconv.ParseFloat accepts
)

// classifyNumber also returns, for numDecimal, the significant integer
// digits and the fraction digits.
func classifyNumber(s string) (k numKind, intDigits, fracDigits int) {
	body := s
	if body != "" && (body[0] == '+' || body[0] == '-') {
		body = body[1:]
	}
	i := 0
	for i < len(body) && body[i] >= '0' && body[i] <= '9' {
		i++
	}
	intPart := body[:i]
	frac := ""
	plain := false
	switch {
	case i == len(body) && i > 0:
		plain = true
	case i < len(body) && body[i] == '.':
		frac = body[i+1:]
		j := 0
		for j < len(frac) && frac[j] >= '0' && frac[j] <= '9' {
			j++
		}
		plain = j == len(frac) && j > 0
	}
	if plain {
		sig := strings.TrimLeft(intPart, "0")
		if frac == "" {
			if _, err := strconv.ParseInt(s, 10, 64); err == nil {
				return numInt, len(sig), 0
			}
		}
		return numDecimal, len(sig), len(frac)
	}
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return numFloat, 0, 0
	}
	return numNone, 0, 0
}

// parseDecimal parses s exactly into an unscaled decimal(prec, scale)
// value. Extra fraction digits must be zeros: decimals are never rounded.
func parseDecimal(s string, prec, scale int) (decimal128.Num, string) {
	neg := false
	body := s
	if body != "" && (body[0] == '+' || body[0] == '-') {
		neg = body[0] == '-'
		body = body[1:]
	}
	intPart, frac, hasPoint := strings.Cut(body, ".")
	if intPart == "" && frac == "" || !allDigits(intPart) || !allDigits(frac) || hasPoint && frac == "" && intPart == "" {
		return decimal128.Num{}, "is not a decimal number"
	}
	intPart = strings.TrimLeft(intPart, "0")
	if len(frac) > scale {
		if strings.Trim(frac[scale:], "0") != "" {
			return decimal128.Num{}, "has more than " + strconv.Itoa(scale) + " decimal places (values are not rounded)"
		}
		frac = frac[:scale]
	}
	if len(intPart) > prec-scale {
		return decimal128.Num{}, "does not fit decimal(" + strconv.Itoa(prec) + ", " + strconv.Itoa(scale) + ")"
	}
	digits := intPart + frac + strings.Repeat("0", scale-len(frac))
	var n decimal128.Num
	if len(digits) <= 18 {
		var v int64
		for _, c := range []byte(digits) {
			v = v*10 + int64(c-'0')
		}
		if neg {
			v = -v
		}
		n = decimal128.FromI64(v)
	} else {
		b, ok := new(big.Int).SetString(digits, 10)
		if !ok {
			return decimal128.Num{}, "is not a decimal number"
		}
		if neg {
			b.Neg(b)
		}
		n = decimal128.FromBigInt(b)
	}
	return n, ""
}

func allDigits(s string) bool {
	for _, c := range []byte(s) {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// roundPrecision rounds a decimal precision up to 9, 18 or 38 (the sizes
// that fit 4, 8 and 16 bytes).
func roundPrecision(p int) int {
	switch {
	case p <= 9:
		return 9
	case p <= 18:
		return 18
	}
	return 38
}

// ---------------------------------------------------------------- others

func isInferBool(s string) bool {
	switch strings.ToLower(s) {
	case "true", "false", "t", "f", "yes", "no":
		return true
	}
	return false
}

func parseBool(s string) (bool, bool) {
	switch strings.ToLower(s) {
	case "true", "t", "yes", "y", "1":
		return true, true
	case "false", "f", "no", "n", "0":
		return false, true
	}
	return false, false
}

func unhex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// parseUUID accepts the canonical 8-4-4-4-12 hexadecimal form.
func parseUUID(s string) ([16]byte, bool) {
	var u [16]byte
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return u, false
	}
	j := 0
	for i := 0; i < 36; {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			i++
			continue
		}
		hi, ok1 := unhex(s[i])
		lo, ok2 := unhex(s[i+1])
		if !ok1 || !ok2 {
			return u, false
		}
		u[j] = hi<<4 | lo
		j++
		i += 2
	}
	return u, true
}

// quoteValue shortens a value for an error message.
func quoteValue(s string) string {
	const max = 60
	if len(s) > max {
		cut := max
		for cut > 0 && s[cut]&0xC0 == 0x80 {
			cut--
		}
		s = s[:cut] + "…"
	}
	return strconv.Quote(s)
}

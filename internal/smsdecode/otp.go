package smsdecode

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxOTPRuneLength bounds OTP classification so long multi-paragraph notices
// (for example roaming guides or terms summaries) are never treated as disposable
// one-time code messages even if they mention verification codes in passing.
const maxOTPRuneLength = 320

const (
	latinOTPLabel = `\b(?:(?:verification|authentication|auth|login|sign[ \t-]?in)[ \t]+code` +
		`|(?:verification|authentication)[ \t]+passcode` +
		`|(?:one[ \t-]?time|single[ \t-]?use)[ \t]+(?:code|password|passcode|pin)|otp)\b`
	germanOTPLabel = `\b(?:einmalcode|einmalpasswort|einmaliger[ \t]+code|anmeldecode|verifizierungscode|authentifizierungscode` +
		`|(?:bestätigungscode|sicherheitscode)[ \t]+(?:zum[ \t]+anmelden|für[ \t]+die[ \t]+anmeldung))\b`
	chineseOTPLabel  = `(?:验证码|驗證碼|校验码|校驗碼|动态码|動態碼|认证码|認證碼|登录码|登入碼|一次性密码|一次性密碼|动态密码|動態密碼)`
	japaneseOTPLabel = `(?:認証コード|ログインコード|ワンタイム(?:パスワード|コード))`
	otpPurpose       = `(?:sign[ \t-]?in(?:to)?|log[ \t-]?in(?:to)?|verify[ \t]+your[ \t]+(?:account|identity|email|phone(?:[ \t]+number)?))`
)

// The label and its digits must be part of the same expression. Restrict the
// words and separators between them so an advisory mentioning codes cannot
// turn a separate amount, ticket number, or phone number into a code.
var otpLabelBeforeDigits = regexp.MustCompile(
	`(?i)(?:` +
		latinOTPLabel + `(?:[ \t]+\(otp\))?(?:[ \t]+for[ \t]+(?:login|sign[ \t-]?in))?(?:[ \t]+is\b)?` +
		`|` + germanOTPLabel + `(?:[ \t]+(?:ist|lautet)\b)?` +
		`|` + chineseOTPLabel + `[ \t　]*(?:为|為|是)?` +
		`|` + japaneseOTPLabel + `[ \t　]*は?` +
		`|\bcode[ \t]+to[ \t]+` + otpPurpose + `[ \t]+is\b` +
		`|\bto[ \t]+activate[ \t]+your[ \t]+(?:account|profile),?[ \t]+enter[ \t]+(?:the[ \t]+)?code\b` +
		`)[ \t　]*(?:[:：=][ \t　]*)?(?:[a-z]{1,4}-[ \t　]*)?$`,
)

var otpLabelAfterDigits = regexp.MustCompile(
	`(?i)^(?:` +
		`[ \t]+is[ \t]+(?:the|your)[ \t]+(?:` + latinOTPLabel + `|code[ \t]+to[ \t]+` + otpPurpose + `\b)` +
		`|[ \t]+ist[ \t]+(?:ihr|der)[ \t]+` + germanOTPLabel +
		`|[ \t　]*(?:是|为|為)(?:(?:您|你)的?)?(?:登录|登入)?` + chineseOTPLabel +
		`|[ \t　]*が[ \t　]*` + japaneseOTPLabel +
		`)`,
)

// A generic “enter code” instruction is insufficient by itself. In this
// construction the purpose comes immediately after the code.
var otpInstructionBeforeDigits = regexp.MustCompile(`(?i)\b(?:use|enter)[ \t]+(?:the[ \t]+)?code[ \t]*(?:[:：][ \t]*)?$`)
var otpPurposeAfterDigits = regexp.MustCompile(`(?i)^[ \t]+to[ \t]+` + otpPurpose + `\b`)

var excludedPrefixWords = [...]string{
	"ending in",
	"ending",
	"tail",
	"尾号",
	"尾號",
	"尾数",
	"尾數",
	"usd",
	"eur",
	"gbp",
	"hkd",
	"cny",
	"rmb",
	"thb",
	"hk$",
	"us$",
	"nt$",
}

var excludedCJKUnits = [...]string{
	"港元", "港币", "港幣", "美元", "英镑", "英鎊", "欧元", "歐元", "泰铢", "泰銖",
	"小时", "小時", "分钟", "分鐘",
	"元", "块", "塊", "年", "月", "日", "天", "秒",
}

var excludedLatinUnits = [...]string{
	"usd", "eur", "euro", "euros", "gbp", "hkd", "cny", "rmb", "thb",
	"gb", "mb", "kb",
	"min", "mins", "minute", "minutes", "sec", "secs", "second", "seconds",
	"hr", "hrs", "hour", "hours", "day", "days",
}

var excludedPermanentCredentialKeywords = [...]string{
	"初始密码", "初始密碼", "永久密码", "永久密碼", "永久有效", "长期有效", "長期有效",
	"initial password", "default password", "permanent password",
	"initial pin", "default pin", "permanent pin", "reusable pin",
	"reusable code", "never expires", "does not expire",
}

// IsVerificationCodeSMS reports whether body is a standalone 4–8 digit ASCII
// message or directly associates a standalone number of that length with
// one-time or authentication wording. Generic access, security, confirmation,
// and discount wording alone is insufficient.
//
// Control messages (such as OMTP Visual Voicemail), permanent credential
// notices, and long informational messages are excluded.
func IsVerificationCodeSMS(body string) bool {
	return ExtractVerificationCode(body) != ""
}

// ExtractVerificationCode returns the 4–8 digit one-time verification code
// found in body, or "" when body is not a verification code SMS.
func ExtractVerificationCode(body string) string {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" || utf8.RuneCountInString(trimmed) > maxOTPRuneLength {
		return ""
	}
	if isPureASCIIDigits(trimmed, 4, 8) {
		return trimmed
	}
	normalized := normalizeVVMBody(trimmed)
	if strings.HasPrefix(normalized, vvmSyncPrefix) || strings.HasPrefix(normalized, vvmStatusPrefix) {
		return ""
	}
	if hasPermanentCredentialKeyword(trimmed) {
		return ""
	}
	return extractAssociatedOTPCode(trimmed)
}

func hasPermanentCredentialKeyword(text string) bool {
	lower := strings.ToLower(text)
	for _, kw := range excludedPermanentCredentialKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func isPureASCIIDigits(s string, minLen, maxLen int) bool {
	if len(s) < minLen || len(s) > maxLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isASCIILetter(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

func extractAssociatedOTPCode(text string) string {
	n := len(text)
	for i := 0; i < n; {
		if !isASCIIDigit(text[i]) {
			_, size := utf8.DecodeRuneInString(text[i:])
			i += size
			continue
		}
		j := i
		for j < n && isASCIIDigit(text[j]) {
			j++
		}
		digitLen := j - i
		if digitLen >= 4 && digitLen <= 8 && isValidOTPDigitSpan(text, i, j) {
			before, after := text[:i], text[j:]
			if otpLabelBeforeDigits.MatchString(before) || otpLabelAfterDigits.MatchString(after) ||
				(otpInstructionBeforeDigits.MatchString(before) && otpPurposeAfterDigits.MatchString(after)) {
				return text[i:j]
			}
		}
		i = j
	}
	return ""
}

func isValidOTPDigitSpan(text string, start, end int) bool {
	if start > 0 {
		prev, prevSize := utf8.DecodeLastRuneInString(text[:start])
		if isASCIILetter(prev) || unicode.IsDigit(prev) {
			return false
		}
		switch prev {
		case '.', '/', '\\', '*', '$', '€', '£', '¥', '฿', '+', '#', '@', '_':
			return false
		case '-':
			// Reject hyphenated dates/numbers like 2026-11-30 or 0800-1234,
			// while permitting alpha-prefixed OTP tokens like G-123456.
			beforeHyphen := start - prevSize
			if beforeHyphen > 0 && isASCIIDigit(text[beforeHyphen-1]) {
				return false
			}
		}
	}

	if end < len(text) {
		next, nextSize := utf8.DecodeRuneInString(text[end:])
		if isASCIILetter(next) || unicode.IsDigit(next) {
			return false
		}
		switch next {
		case '/', '\\', '%', '$', '€', '£', '¥', '฿', ':', '@', '_', '*':
			return false
		case '.', ',', '，':
			// Preserve ordinary punctuation while excluding decimal amounts.
			afterSeparator := end + nextSize
			if afterSeparator < len(text) && isASCIIDigit(text[afterSeparator]) {
				return false
			}
		case '-':
			afterHyphen := end + nextSize
			if afterHyphen < len(text) && (isASCIIDigit(text[afterHyphen]) || isASCIILetter(rune(text[afterHyphen]))) {
				return false
			}
		}
	}

	// Inspect preceding word (skip horizontal whitespace) for card-tail or currency markers.
	prefix := strings.TrimRightFunc(text[:start], unicode.IsSpace)
	prefixLower := strings.ToLower(prefix)
	for _, marker := range excludedPrefixWords {
		if strings.HasSuffix(prefixLower, marker) {
			before := len(prefixLower) - len(marker)
			if before == 0 || !isASCIILetter(rune(prefixLower[before-1])) {
				return false
			}
		}
	}

	// Inspect trailing unit/currency word (skip horizontal whitespace).
	suffix := strings.TrimLeftFunc(text[end:], unicode.IsSpace)
	for _, unit := range excludedCJKUnits {
		if strings.HasPrefix(suffix, unit) {
			return false
		}
	}
	suffixLower := strings.ToLower(suffix)
	for _, unit := range excludedLatinUnits {
		if strings.HasPrefix(suffixLower, unit) {
			after := len(unit)
			if after == len(suffixLower) || !isASCIILetter(rune(suffixLower[after])) {
				return false
			}
		}
	}

	return true
}

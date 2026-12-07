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

var cjkOTPKeywords = [...]string{
	// Simplified Chinese
	"验证码", "校验码", "动态码", "认证码", "确认码", "安全码", "登录码", "一次性密码", "动态密码",
	// Traditional Chinese
	"驗證碼", "校驗碼", "動態碼", "認證碼", "確認碼", "安全碼", "登入碼", "一次性密碼", "動態密碼",
	// Japanese
	"認証コード", "確認コード",
}

var latinOTPKeywordPattern = regexp.MustCompile(
	`(?i)(?:` +
		`\b(?:verification|security|confirmation|authentication|auth|login|sign[-\s]?in|access|activation|one[-\s]?time)\s+(?:code|password|passcode|pin)\b` +
		`|\b(?:otp|passcode|bestätigungscode|sicherheitscode)\b` +
		`|\bis\s+(?:the|your)\s+(?:[\w-]+\s+){0,3}code\b` +
		`|\benter\s+(?:the\s+)?code\b` +
		`|\byour\s+(?:[\w-]+\s+){0,2}code\s+is\b` +
		`)`,
)

var excludedPrefixWords = [...]string{
	"ending in",
	"ending",
	"tail",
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
	"初始密码",
	"初始密碼",
	"initial password",
	"default password",
}

// IsVerificationCodeSMS reports whether body is a disposable numeric one-time
// verification message: either a standalone 4-8 digit numeric message or a
// short template message containing both an explicit OTP keyword and a
// standalone 4-8 digit verification code.
//
// Control messages (such as OMTP Visual Voicemail), initial/permanent account
// credential notices, long informational texts, and messages whose digits only
// represent amounts, dates, units, or card tails return false.
func IsVerificationCodeSMS(body string) bool {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return false
	}
	normalized := normalizeVVMBody(trimmed)
	if strings.HasPrefix(normalized, vvmSyncPrefix) || strings.HasPrefix(normalized, vvmStatusPrefix) {
		return false
	}
	if isPureASCIIDigits(trimmed, 4, 8) {
		return true
	}
	if utf8.RuneCountInString(trimmed) > maxOTPRuneLength {
		return false
	}
	if hasPermanentCredentialKeyword(trimmed) {
		return false
	}
	if !hasOTPKeyword(trimmed) {
		return false
	}
	return hasStandaloneOTPCode(trimmed)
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

func hasOTPKeyword(text string) bool {
	for _, kw := range cjkOTPKeywords {
		if strings.Contains(text, kw) {
			return true
		}
	}
	return latinOTPKeywordPattern.MatchString(text)
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isASCIILetter(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

func hasStandaloneOTPCode(text string) bool {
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
			return true
		}
		i = j
	}
	return false
}

func isValidOTPDigitSpan(text string, start, end int) bool {
	if start > 0 {
		prev, prevSize := utf8.DecodeLastRuneInString(text[:start])
		if isASCIILetter(prev) {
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
		if isASCIILetter(next) {
			return false
		}
		switch next {
		case '/', '\\', '%', '$', '€', '£', '¥', '฿', ':', '@', '_', '*':
			return false
		case '.':
			// Reject decimal numbers like 1500.00 while allowing sentence-ending periods ("code: 420346. Thank you.").
			afterDot := end + nextSize
			if afterDot < len(text) && isASCIIDigit(text[afterDot]) {
				return false
			}
		case '-':
			afterHyphen := end + nextSize
			if afterHyphen < len(text) && isASCIIDigit(text[afterHyphen]) {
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

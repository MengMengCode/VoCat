package smsdecode

import (
	"strings"
	"testing"
)

func TestIsVerificationCodeSMS_MatchesPositiveCases(t *testing.T) {
	positives := []struct {
		name string
		body string
	}{
		{"pure_6_digits", "314159"},
		{"pure_4_digits_with_whitespace", "  4829 \n"},
		{"pure_8_digits", "83920174"},
		{"zh_simplified_bracket_brand", "【Example】验证码：271828，您正在执行敏感操作，5分钟内有效，请勿泄漏。"},
		{"zh_simplified_link_prefix", "592653 是您的登录验证码"},
		{"zh_simplified_apple_style", "你的账户验证码是 141421，切勿向任何人泄露，以防账户被盗。"},
		{"zh_traditional_prefixed_token", "服務提示：切勿向第三者透露此驗證碼。要啟動賬戶，請輸入驗證碼Abc- 173205"},
		{"google_hyphen_prefix", "G-582910 is your verification code."},
		{"en_verification_code_colon", "Service Verification code: 223606. Thank you."},
		{"en_is_the_code_to_sign_in", "244948 is the code to sign into your account. This code expires in 10 minutes."},
		{"en_enter_code_activation", "Thanks for registering - to activate your profile enter code 264575 into the app."},
		{"en_otp_keyword", "Your OTP for login is 504912. Do not share it with anyone."},
		{"en_trailing_period_eof", "Your security code is 619204."},
		{"de_confirmation_code", "Ihr Bestätigungscode lautet: 394812"},
		{"ja_auth_code", "認証コード: 718293（有効期限10分）"},
	}

	for _, tc := range positives {
		t.Run(tc.name, func(t *testing.T) {
			if !IsVerificationCodeSMS(tc.body) {
				t.Fatalf("expected IsVerificationCodeSMS(%q) = true, got false", tc.body)
			}
		})
	}
}

func TestIsVerificationCodeSMS_RejectsNonOTPMessages(t *testing.T) {
	negatives := []struct {
		name string
		body string
	}{
		{"empty", ""},
		{"short_menu_reply_digit", "1"},
		{"three_digits", "123"},
		{"phone_number_digits_only", "447700900123"},
		{"nine_digits_only", "123456789"},
		{"bank_card_ending_wallet", "You have successfully added your card ending 1234 to mobile wallet."},
		{"bank_card_asterisk_tail", "Congratulations! Your card *4321 has been added to your wallet."},
		{"carrier_topup_promo_with_year", "Verpass nicht Deinen Bonus: Lad jetzt 15 Euro bis zum 30/11/2026 auf!"},
		{"roaming_notice_hk", "服務提示: 你的電話號碼正於漫遊狀態! 你的數據漫遊通行證已經用完。"},
		{"roaming_guide_tips", "Tips for Using Roaming while abroad: 1. Turn off cloud backups. 2. Dial *129*1# to disable data."},
		{"security_alert_no_otp", "To protect your account, we have temporarily blocked your card due to unusual activity."},
		{"keyword_without_standalone_code_amount_and_tail", "安全提示：您尾号 *4321 的卡片消费 1500 元，请勿向他人透露验证码。"},
		{"keyword_with_decimal_amount_only", "Alert: transaction 1500.50 declined without verification code."},
		{"keyword_with_only_iso_date", "您的验证码服务协议已于 2026-11-30 更新。"},
		{"keyword_with_data_quota", "套餐提醒：本月剩余流量 2048MB，登录需使用验证码。"},
		{"initial_password_notice_mentioning_otp", "您好，您的登录账户为07700900123，初始密码为123456，请勿将密码或验证码转告他人。"},
		{"compound_password_or_email_token", "Account notice: token 4829@Abcd9876 updated; never share your verification code."},
		{"masked_card_prefix", "Security reminder: card 6222****88 is active; do not share any verification code."},
		{"vvm_sync_control", "//VVM:SYNC:ev=NM;id=51;c=9;t=v;s=15555550123;dt=30/11/2026 13:53 -0800;l=55"},
		{"vvm_status_control", "//VVM:STATUS:st=R;rc=0;srv=vvm.example.com;u=user;pw=123456"},
		{"overlong_article_mentioning_otp", strings.Repeat("这是一段很长的运营商服务条款与漫游资费说明。", 20) + "验证码：123456"},
	}

	for _, tc := range negatives {
		t.Run(tc.name, func(t *testing.T) {
			if IsVerificationCodeSMS(tc.body) {
				t.Fatalf("expected IsVerificationCodeSMS(%q) = false, got true", tc.body)
			}
		})
	}
}

package smsdecode

import (
	"strings"

	"vocat/internal/i18n"
)

// Visual Voicemail (OMTP VVM / GSMA TS.46) control messages. The operator
// sends them as application-port SMS that a phone's dialer consumes and never
// shows; VoCat has no VVM client, so they land in the inbox as raw text:
//
//	//VVM:SYNC:ev=NM;id=51;c=9;t=v;s=15555550123;dt=30/11/2026 13:53 -0800;l=55
//	//VVM:STATUS:st=R;rc=0;srv=...;u=...;pw=...
//
// The prefix is the OMTP default; operators with a different client prefix
// are left unchanged.
const (
	vvmSyncPrefix   = "//VVM:SYNC:"
	vvmStatusPrefix = "//VVM:STATUS:"
)

// Voicemail is a new-message SYNC notification: one deposit in the mailbox.
// Its fields are whatever the body says; nothing proves the operator sent it.
type Voicemail struct {
	Sender string // caller number; empty when withheld
	Unread string // new messages in the mailbox, as sent
	Length string // seconds, as sent
}

// ParseVoicemail reports whether body announces a new voice message.
func ParseVoicemail(body string) (Voicemail, bool) {
	fields, ok := vvmSyncFields(normalizeVVMBody(body))
	if !ok || fields["ev"] != "NM" || (fields["t"] != "v" && fields["t"] != "") {
		return Voicemail{}, false
	}
	return Voicemail{Sender: fields["s"], Unread: fields["c"], Length: fields["l"]}, true
}

// Port-addressed 8-bit SMS bodies are stored as hex. Decode them only here so
// previews and notifications can recognize VVM while keeping the stored body.
func normalizeVVMBody(value string) string {
	if raw, ok := decodeHexPayload(value); ok {
		text := strings.TrimSpace(string(raw))
		if strings.HasPrefix(text, vvmSyncPrefix) || strings.HasPrefix(text, vvmStatusPrefix) {
			return text
		}
	}
	return strings.TrimSpace(value)
}

func vvmSyncFields(value string) (map[string]string, bool) {
	if !strings.HasPrefix(value, vvmSyncPrefix) {
		return nil, false
	}
	fields := map[string]string{}
	for _, field := range strings.Split(value[len(vvmSyncPrefix):], ";") {
		if key, content, found := strings.Cut(field, "="); found {
			fields[strings.TrimSpace(key)] = strings.TrimSpace(content)
		}
	}
	return fields, true
}

// decodeVVMText turns a VVM control message into the line a phone would show.
// STATUS carries the mailbox IMAP user name and password, so its preview
// names the message and none of its fields.
func decodeVVMText(value string) (string, bool) {
	value = normalizeVVMBody(value)
	if strings.HasPrefix(value, vvmStatusPrefix) {
		return i18n.T("语音信箱服务状态"), true
	}
	fields, ok := vvmSyncFields(value)
	if !ok {
		return "", false
	}
	var text string
	switch fields["ev"] {
	case "NM":
		text = i18n.T(vvmMessageKind(fields["t"]))
		if sender := fields["s"]; sender != "" {
			text += i18n.Tf("，来自 %s", sender)
		}
		if length := fields["l"]; length != "" && fields["t"] != "f" { // a fax length is in pages
			text += i18n.Tf("（%s 秒）", length)
		}
	case "MBU":
		text = i18n.T("语音信箱已更新")
	case "GU":
		text = i18n.T("语音信箱问候语已更新")
	default:
		return "", false
	}
	if count := fields["c"]; count != "" && fields["ev"] != "GU" {
		text += i18n.Tf("，共 %s 条未读", count)
	}
	return text, true
}

func vvmMessageKind(kind string) string {
	switch kind {
	case "o":
		return "新视频留言"
	case "f":
		return "新传真"
	default: // "v", and the rarer infotainment / ECC kinds
		return "新语音留言"
	}
}

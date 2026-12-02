package smsdecode

import (
	"testing"
	"time"

	"vocat/internal/i18n"
)

func TestPreviewSummarizesVisualVoicemailMessages(t *testing.T) {
	defer i18n.Set(i18n.Lang())
	// Captured from T-Mobile US (sender 127, application port 1808); caller number replaced.
	captured := "//VVM:SYNC:ev=NM;id=51;c=9;t=v;s=15555550123;dt=30/11/2026 13:53 -0800;l=55"
	i18n.Set("zh")
	if got, want := Preview(captured), "新语音留言，来自 15555550123（55 秒），共 9 条未读"; got != want {
		t.Errorf("zh Preview = %q, want %q", got, want)
	}
	i18n.Set("en")
	for body, want := range map[string]string{
		captured: "New voicemail from 15555550123 (55 s), 9 new",
		"//VVM:SYNC:ev=NM;id=7;c=1;t=v;s=;dt=02/08/2008 12:53 +0200;l=30":           "New voicemail (30 s), 1 new",
		"//VVM:SYNC:ev=NM;id=8;c=2;t=f;s=15555550123;dt=02/08/2008 12:53 +0200;l=3": "New fax from 15555550123, 2 new",
		"//VVM:SYNC:ev=MBU;c=0": "Voicemail mailbox updated, 0 new",
		"//VVM:SYNC:ev=GU;c=1":  "Voicemail greeting updated",
		// The IMAP credentials of a STATUS message never reach the preview.
		"//VVM:STATUS:st=R;rc=0;srv=vvm.example.net;ipt=143;u=15555550100;pw=secret": "Voicemail service status",
	} {
		if got := Preview(body); got != want {
			t.Errorf("en Preview(%q) = %q, want %q", body, got, want)
		}
	}
}

func TestPreviewLeavesOtherBodiesUnchanged(t *testing.T) {
	for _, body := range []string{
		"//VVM:SYNC:id=51;c=9",            // no event
		"//VVM:SYNC:ev=XX;c=1",            // unknown event
		"see //VVM:SYNC:ev=NM;c=1 in log", // quoted inside ordinary text
		"//VZWVVM:SYNC:ev=NM;c=1",         // another operator's prefix
		"Hello",
	} {
		if got := Preview(body); got != body {
			t.Errorf("Preview(%q) = %q, want it unchanged", body, got)
		}
	}
}

func TestParseVoicemail(t *testing.T) {
	got, ok := ParseVoicemail("//VVM:SYNC:ev=NM;id=51;c=9;t=v;s=15555550123;dt=30/11/2026 13:53 -0800;l=55")
	want := time.Date(2026, 11, 30, 21, 53, 0, 0, time.UTC)
	if !ok || got.Sender != "15555550123" || got.Unread != "9" || got.Length != "55" || !got.Time.Equal(want) {
		t.Fatalf("ParseVoicemail = (%+v, %v)", got, ok)
	}
	if got, ok := ParseVoicemail("//VVM:SYNC:ev=NM;c=1;t=v;dt=yesterday"); !ok || !got.Time.IsZero() {
		t.Fatalf("unreadable date: (%+v, %v), want ok with zero time", got, ok)
	}
	for _, body := range []string{"//VVM:SYNC:ev=MBU;c=0", "//VVM:SYNC:ev=NM;c=1;t=f", "//VVM:STATUS:st=R", "Hello"} {
		if _, ok := ParseVoicemail(body); ok {
			t.Errorf("ParseVoicemail(%q) accepted", body)
		}
	}
}

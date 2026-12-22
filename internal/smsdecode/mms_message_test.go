package smsdecode

import (
	"encoding/hex"
	"testing"
	"time"
)

func TestParseMMSNotification(t *testing.T) {
	received := time.Date(2026, 12, 22, 1, 52, 45, 0, time.UTC)
	notification, ok := ParseHexMMSNotification(capturedMMSHex, received)
	if !ok {
		t.Fatal("captured notification was rejected")
	}
	if notification.ContentLocation != "http://mmsc4:8002/zftn-3ccb6431-2eb9-4961-ba7c-0229285aaf4b/" ||
		notification.TransactionID != "zftn-3ccb6431-2eb9-4961-ba7c-0229285aaf4b" ||
		notification.Subject != capturedMMSSubject || notification.Size != 229252 {
		t.Fatalf("notification = %+v", notification)
	}
	if notification.ExpiresAt.IsZero() {
		t.Fatal("expiry was not decoded")
	}

	raw, _ := hex.DecodeString(capturedMMSHex)
	withUDH := append([]byte{6, 5, 4, 0x0b, 0x84, 0x23, 0xf0}, raw...)
	if got, ok := ParseMMSNotification(withUDH, received); !ok || got != notification {
		t.Fatalf("notification with a user data header = %+v, %v", got, ok)
	}
	if _, ok := ParseMMSNotification(raw[:100], received); ok {
		t.Fatal("notification without a content location was accepted")
	}
}

func TestParseMMSNotificationRelativeExpiryAndSender(t *testing.T) {
	received := time.Unix(1_700_000_000, 0).UTC()
	body := []byte{0x8c, 0x82, 0x98, 'T', 0, 0x8d, 0x92, 0x89, 0x18, 0x80}
	body = append(body, "+15551230000/TYPE=PLMN\x00"...)
	body = append(body, 0x88, 4, 0x81, 2, 0x0e, 0x10, 0x8e, 2, 0x01, 0x00, 0x83)
	body = append(body, "http://mms.example/1\x00"...)
	got, ok := ParseMMSNotification(append([]byte{1, 6, 1, 0xbe}, body...), received)
	if !ok || got.From != "+15551230000" || got.Size != 256 || !got.ExpiresAt.Equal(received.Add(time.Hour)) {
		t.Fatalf("notification = %+v, %v", got, ok)
	}
}

func testUintvar(value int) []byte {
	result := []byte{byte(value & 0x7f)}
	for value >>= 7; value > 0; value >>= 7 {
		result = append([]byte{byte(value&0x7f) | 0x80}, result...)
	}
	return result
}

func testMMSPart(headers, data []byte) []byte {
	result := append(testUintvar(len(headers)), testUintvar(len(data))...)
	return append(append(result, headers...), data...)
}

func testMMSDocument() []byte {
	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 300)...)
	document := []byte{0x8c, 0x84, 0x98, 'T', '1', 0, 0x8d, 0x92, 0x85, 4, 0x65, 0, 0, 0, 0x89, 0x0e, 0x80}
	document = append(document, "+15551230000\x00"...)
	document = append(document, 0x96, 4, 0xea, 'H', 'i', 0)
	document = append(document, 0x84, 0x1b, 0xb3, 0x89)
	document = append(document, "application/smil\x00"...)
	document = append(document, 0x8a, '<', 's', 'm', 'i', 'l', '>', 0)
	document = append(document, 3)
	document = append(document, testMMSPart([]byte("application/smil\x00"), []byte("<smil/>"))...)
	document = append(document, testMMSPart([]byte{3, 0x83, 0x81, 0xea}, []byte("你好 MMS"))...)
	document = append(document, testMMSPart(append([]byte("image/jpg\x00\x8e"), "../a/pic.png\x00"...), png)...)
	return document
}

func TestParseMMSMessage(t *testing.T) {
	message, err := ParseMMSMessage(testMMSDocument())
	if err != nil {
		t.Fatal(err)
	}
	if message.From != "+15551230000" || message.Subject != "Hi" || message.TransactionID != "T1" || len(message.Parts) != 2 {
		t.Fatalf("message = %+v", message)
	}
	if message.Parts[0].Text != "你好 MMS" {
		t.Fatalf("text part = %+v", message.Parts[0])
	}
	if picture := message.Parts[1]; picture.ContentType != "image/png" || picture.Name != "pic.png" || len(picture.Data) != 308 {
		t.Fatalf("picture = %s %q %d", picture.ContentType, picture.Name, len(picture.Data))
	}
}

func TestParseMMSMessageRejectsRefusalAndTruncation(t *testing.T) {
	if _, err := ParseMMSMessage([]byte{0x8c, 0x84, 0x8d, 0x92, 0x99, 0xe2}); err == nil {
		t.Fatal("refused retrieval was accepted")
	}
	document := testMMSDocument()
	if _, err := ParseMMSMessage(document[:len(document)-1]); err == nil {
		t.Fatal("truncated message was accepted")
	}
	if _, err := ParseMMSMessage([]byte("<html>login</html>")); err == nil {
		t.Fatal("HTML page was accepted")
	}
}

func TestMMSNotifyResponse(t *testing.T) {
	if got := hex.EncodeToString(EncodeMMSNotifyResponse("T1")); got != "8c83985431008d929581" {
		t.Fatalf("response = %s", got)
	}
}

func FuzzParseMMSMessage(f *testing.F) {
	f.Add(testMMSDocument())
	f.Fuzz(func(_ *testing.T, data []byte) {
		_, _ = ParseMMSMessage(data)
		_, _ = ParseMMSNotification(data, time.Unix(0, 0))
	})
}

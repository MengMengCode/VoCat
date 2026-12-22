package smsdecode

import (
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
)

const (
	mmsRetrieveConf   byte = 0x84
	mmsNotifyRespInd  byte = 0x83
	mmsStatusOK       byte = 0x80
	mmsStatusReceived byte = 0x81

	wspHeaderContentLocation byte = 0x0e
	wspHeaderContentID       byte = 0x40

	// MaxMMSParts bounds the parts accepted from one multimedia message.
	MaxMMSParts = 64
)

// MMSNotification is an m-notification-ind: the announcement, delivered as a
// WAP Push SMS, that a multimedia message is waiting on the carrier MMSC.
type MMSNotification struct {
	TransactionID   string
	ContentLocation string
	From            string
	Subject         string
	Size            int64
	// ExpiresAt is zero when the carrier did not announce an expiry.
	ExpiresAt time.Time
}

// MMSPart is one body part of a retrieved multimedia message.
type MMSPart struct {
	ContentType string // lower case, without parameters
	Name        string
	Text        string // decoded text of a text/plain part
	Data        []byte
}

// MMSMessage is a retrieved multimedia message (m-retrieve-conf).
type MMSMessage struct {
	TransactionID string
	From          string
	Subject       string
	Parts         []MMSPart
}

// ParseMMSNotification reads an MMS notification from complete 8-bit SMS user
// data, with or without its user data header. receivedAt anchors an expiry the
// carrier expressed relative to delivery.
func ParseMMSNotification(payload []byte, receivedAt time.Time) (MMSNotification, bool) {
	contentType, body, ok := parseWSPPush(payload)
	if !ok && len(payload) > 0 && int(payload[0])+1 < len(payload) {
		contentType, body, ok = parseWSPPush(payload[int(payload[0])+1:])
	}
	if !ok || normalizeContentType(contentType) != "application/vnd.wap.mms-message" {
		return MMSNotification{}, false
	}
	var result MMSNotification
	notification := false
	_, _, err := walkMMSHeaders(body, func(tag byte, value []byte) {
		switch tag {
		case mmsMessageType:
			notification = value[0] == mmsNotificationInd
		case mmsTransactionID:
			result.TransactionID = wspText(value)
		case mmsContentLocation:
			result.ContentLocation = wspText(value)
		case mmsFrom:
			result.From = decodeMMSFrom(value)
		case mmsSubject:
			result.Subject = decodeMMSString(value)
		case mmsMessageSize:
			result.Size, _ = wspInteger(value)
		case mmsExpiry:
			result.ExpiresAt = decodeMMSExpiry(value, receivedAt)
		}
	})
	if err != nil || !notification || result.ContentLocation == "" {
		return MMSNotification{}, false
	}
	return result, true
}

// ParseHexMMSNotification is ParseMMSNotification for hexadecimal user data.
func ParseHexMMSNotification(value string, receivedAt time.Time) (MMSNotification, bool) {
	payload, err := hex.DecodeString(strings.TrimSpace(value))
	if err != nil {
		return MMSNotification{}, false
	}
	return ParseMMSNotification(payload, receivedAt)
}

// ParseMMSMessage decodes the document an MMSC returns for a notification's
// content location.
func ParseMMSMessage(data []byte) (MMSMessage, error) {
	var result MMSMessage
	var kind, status byte
	statusText := ""
	contentType, body, err := walkMMSHeaders(data, func(tag byte, value []byte) {
		switch tag {
		case mmsMessageType:
			kind = value[0]
		case mmsRetrieveStatus:
			status = value[0]
		case mmsRetrieveText:
			statusText = decodeMMSString(value)
		case mmsTransactionID:
			result.TransactionID = wspText(value)
		case mmsFrom:
			result.From = decodeMMSFrom(value)
		case mmsSubject:
			result.Subject = decodeMMSString(value)
		}
	})
	if err != nil {
		return MMSMessage{}, err
	}
	if kind != mmsRetrieveConf {
		return MMSMessage{}, errors.New("MMSC response is not a retrieved multimedia message")
	}
	if status != 0 && status != mmsStatusOK {
		return MMSMessage{}, fmt.Errorf("MMSC refused retrieval with status 0x%02x %s", status, statusText)
	}
	if contentType == nil {
		return MMSMessage{}, errors.New("multimedia message has no content")
	}
	media := parseWSPMedia(contentType)
	if !strings.HasPrefix(media.name, "multipart/") && !strings.HasPrefix(media.name, "application/vnd.wap.multipart.") {
		result.Parts = []MMSPart{buildMMSPart(media, "", body)}
		return result, nil
	}
	result.Parts, err = parseMMSMultipart(body)
	return result, err
}

// EncodeMMSNotifyResponse builds the m-notifyresp-ind confirming retrieval, so
// the MMSC stops announcing the message again.
func EncodeMMSNotifyResponse(transactionID string) []byte {
	result := []byte{mmsMessageType, mmsNotifyRespInd, mmsTransactionID}
	result = append(result, strings.ReplaceAll(transactionID, "\x00", "")...)
	return append(result, 0, mmsVersion, 0x92, mmsStatus, mmsStatusReceived)
}

// walkMMSHeaders visits every MMS header value. Content-Type is by definition
// the last header; its value and the remaining body are returned.
func walkMMSHeaders(data []byte, visit func(tag byte, value []byte)) (contentType, body []byte, err error) {
	for index := 0; index < len(data); {
		tag := data[index]
		if tag < 0x80 {
			// Application header: token text followed by a text value.
			var ok bool
			if index, ok = skipTextString(data, index); !ok {
				return nil, nil, errors.New("malformed MMS application header")
			}
			index, _ = skipTextString(data, index)
			continue
		}
		end, ok := wspValueEnd(data, index+1)
		if !ok {
			return nil, nil, fmt.Errorf("malformed MMS header 0x%02x", tag)
		}
		value := data[index+1 : end]
		if tag == mmsContentType {
			return value, data[end:], nil
		}
		visit(tag, value)
		index = end
	}
	return nil, nil, nil
}

// wspValueEnd applies the generic WSP header value framing (WSP §8.4.1.2). A
// successful result always covers at least one octet.
func wspValueEnd(data []byte, index int) (int, bool) {
	if index >= len(data) {
		return index, false
	}
	switch {
	case data[index] >= 0x80:
		return index + 1, true
	case data[index] <= 31:
		return skipValueLengthPayload(data, index)
	default:
		return skipTextString(data, index)
	}
}

func wspText(value []byte) string {
	text, _, _ := readCString(value, 0)
	return strings.TrimSpace(strings.TrimPrefix(text, "\x7f"))
}

// wspInteger reads a Short-integer or Long-integer.
func wspInteger(value []byte) (int64, bool) {
	if len(value) == 0 {
		return 0, false
	}
	if value[0] >= 0x80 {
		return int64(value[0] & 0x7f), true
	}
	length := int(value[0])
	if length < 1 || length > 7 || length+1 > len(value) {
		return 0, false
	}
	result := int64(0)
	for _, octet := range value[1 : length+1] {
		result = result<<8 | int64(octet)
	}
	return result, true
}

func decodeMMSString(value []byte) string {
	text, _, _ := decodeEncodedString(value)
	return strings.TrimSpace(strings.TrimPrefix(text, "\x7f"))
}

func decodeMMSFrom(value []byte) string {
	length, index, ok := readValueLength(value, 0)
	if !ok || length < 2 || index+length > len(value) || value[index] != 0x80 {
		return "" // Insert-address-token: the sender is withheld.
	}
	address := decodeMMSString(value[index+1 : index+length])
	if cut := strings.Index(strings.ToUpper(address), "/TYPE="); cut >= 0 {
		address = address[:cut]
	}
	return address
}

func decodeMMSExpiry(value []byte, receivedAt time.Time) time.Time {
	length, index, ok := readValueLength(value, 0)
	if !ok || length < 2 || index+length > len(value) {
		return time.Time{}
	}
	seconds, ok := wspInteger(value[index+1 : index+length])
	if !ok {
		return time.Time{}
	}
	if value[index] == 0x81 {
		if seconds > int64((10 * 365 * 24 * time.Hour).Seconds()) {
			return time.Time{}
		}
		return receivedAt.UTC().Add(time.Duration(seconds) * time.Second)
	}
	return time.Unix(seconds, 0).UTC()
}

type wspMedia struct {
	name    string
	charset int
	file    string
}

var wspMediaTypes = map[byte]string{
	0x01: "text/*", 0x02: "text/html", 0x03: "text/plain",
	0x06: "text/x-vcalendar", 0x07: "text/x-vcard", 0x08: "text/vnd.wap.wml",
	0x0b: "multipart/*", 0x0c: "multipart/mixed", 0x0d: "multipart/form-data",
	0x0e: "multipart/byteranges", 0x0f: "multipart/alternative",
	0x1c: "image/*", 0x1d: "image/gif", 0x1e: "image/jpeg", 0x1f: "image/tiff",
	0x20: "image/png", 0x21: "image/vnd.wap.wbmp",
	0x22: "application/vnd.wap.multipart.*", 0x23: "application/vnd.wap.multipart.mixed",
	0x24: "application/vnd.wap.multipart.form-data", 0x25: "application/vnd.wap.multipart.byteranges",
	0x26: "application/vnd.wap.multipart.alternative", 0x27: "application/xml", 0x28: "text/xml",
	0x33: "application/vnd.wap.multipart.related", 0x4f: "audio/*", 0x50: "video/*",
}

func parseWSPMedia(value []byte) wspMedia {
	media := wspMedia{name: "application/octet-stream"}
	if len(value) == 0 {
		return media
	}
	if value[0] <= 31 {
		length, index, ok := readValueLength(value, 0)
		if !ok || index+length > len(value) || length == 0 {
			return media
		}
		value = value[index : index+length]
	}
	index := 1
	if value[0] >= 0x80 {
		if name, ok := wspMediaTypes[value[0]&0x7f]; ok {
			media.name = name
		}
	} else {
		text, next, _ := readCString(value, 0)
		index = next
		if name, parameters, err := mime.ParseMediaType(text); err == nil {
			media.name = name
			media.file = parameters["name"]
		} else if name := normalizeContentType(text); name != "" {
			media.name = name
		}
	}
	for index < len(value) {
		var token string
		if value[index] >= 0x80 {
			token = strconv.Itoa(int(value[index] & 0x7f))
			index++
		} else {
			text, next, _ := readCString(value, index)
			token, index = strings.ToLower(text), next
		}
		end, ok := wspValueEnd(value, index)
		if !ok {
			break
		}
		switch token {
		case "1", "charset":
			if charset, ok := wspInteger(value[index:end]); ok {
				media.charset = int(charset)
			} else if strings.EqualFold(wspText(value[index:end]), "utf-8") {
				media.charset = charsetUTF8
			}
		case "5", "23", "name":
			media.file = strings.Trim(wspText(value[index:end]), `"`)
		}
		index = end
	}
	return media
}

func parseMMSMultipart(body []byte) ([]MMSPart, error) {
	count, index, ok := readUintvar(body, 0)
	if !ok || count > MaxMMSParts {
		return nil, errors.New("multimedia message has an invalid part count")
	}
	parts := make([]MMSPart, 0, count)
	for number := 1; number <= count; number++ {
		headersLength, next, headersOK := readUintvar(body, index)
		dataLength, start, dataOK := readUintvar(body, next)
		if !headersOK || !dataOK || headersLength > len(body)-start || dataLength > len(body)-start-headersLength {
			return nil, fmt.Errorf("multimedia message part %d is truncated", number)
		}
		headers := body[start : start+headersLength]
		data := body[start+headersLength : start+headersLength+dataLength]
		index = start + headersLength + dataLength
		end, ok := wspValueEnd(headers, 0)
		if !ok {
			return nil, fmt.Errorf("multimedia message part %d has no content type", number)
		}
		media := parseWSPMedia(headers[:end])
		if media.name == "application/smil" {
			continue // Slide layout; the inbox shows parts in order instead.
		}
		parts = append(parts, buildMMSPart(media, mmsPartName(headers[end:]), data))
	}
	return parts, nil
}

func mmsPartName(headers []byte) string {
	location, contentID := "", ""
	for index := 0; index < len(headers); {
		tag := headers[index]
		var end int
		var ok bool
		if tag >= 0x80 {
			index++
		} else if index, ok = skipTextString(headers, index); !ok {
			break
		}
		if end, ok = wspValueEnd(headers, index); !ok {
			break
		}
		switch tag & 0x7f {
		case wspHeaderContentLocation:
			if tag >= 0x80 {
				location = wspText(headers[index:end])
			}
		case wspHeaderContentID:
			if tag >= 0x80 {
				contentID = strings.Trim(wspText(headers[index:end]), `"<>`)
			}
		}
		index = end
	}
	if location != "" {
		return location
	}
	return contentID
}

func buildMMSPart(media wspMedia, name string, data []byte) MMSPart {
	if media.file != "" {
		name = media.file
	}
	part := MMSPart{ContentType: media.name, Name: cleanMMSPartName(name), Data: data}
	if part.ContentType == "text/plain" {
		if text, ok := decodeTextWithCharset(data, media.charset); ok {
			part.Text = text
		} else {
			part.Text = decodeLatin1(data)
		}
		return part
	}
	// Handsets mislabel pictures ("image/jpg", "image/*", octet-stream), which
	// browsers then refuse. Trust the bytes for the formats Go recognizes.
	if !strings.HasPrefix(part.ContentType, "text/") {
		detected := http.DetectContentType(data)
		if strings.HasPrefix(detected, "image/") {
			part.ContentType = detected
		}
	}
	return part
}

func cleanMMSPartName(name string) string {
	name = path.Base(strings.ReplaceAll(name, `\`, "/"))
	name = strings.Map(func(character rune) rune {
		if character < 0x20 || character == 0x7f || character == '"' {
			return -1
		}
		return character
	}, strings.ToValidUTF8(name, ""))
	if name == "." || name == "/" || name == ".." {
		return ""
	}
	if runes := []rune(name); len(runes) > 120 {
		name = string(runes[len(runes)-120:])
	}
	return name
}

package modem

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	testRecordingName = "vocat_0123456789abcdef.wav"
	testFileList      = "AT+QFLST=\"" + testRecordingName + "\"\r"
	testFileDownload  = "AT+QFDWL=\"" + testRecordingName + "\"\r"
)

func testListing(size int) transportStep {
	return transportStep{write: testFileList, chunks: []string{
		fmt.Sprintf("\r\n+QFLST: \"UFS:%s\",%d\r\nOK\r\n", testRecordingName, size),
	}}
}

func TestSessionDownloadFilePreservesBinaryAndURCs(t *testing.T) {
	// Includes leading CRLF, NUL, a final result, a fake URC, a non-UTF-8
	// octet, and an odd number of bytes. Its word-wise XOR is 0xa16f.
	const file = "\r\n\x00 OK\r\nRING\r\n\xff"
	transport := &transcriptTransport{steps: []transportStep{
		testListing(len(file)),
		{write: testFileDownload, chunks: []string{
			testFileDownload + "\r\n+QAUDRIND: 0\r\nCON", "NECT\r", "\n" + file[:10],
			file[10:] + "\r\n+QFDWL: 15, A16F\r\n+CMTI: \"SM\",3\r\nOK\r\n",
		}},
	}}
	session := newTestSession(t, transport)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := session.DownloadFile(ctx, testRecordingName, len(file))
	if err != nil || string(got) != file {
		t.Fatalf("binary recording mismatch, bytes=%d err=%v", len(got), err)
	}
	for _, want := range []string{"+QAUDRIND: 0", "+CMTI: \"SM\",3"} {
		line, err := session.WaitURC(ctx, func(string) bool { return true })
		if err != nil || line != want {
			t.Fatalf("expected modem notification %q, err=%v", want, err)
		}
	}
}

func TestSessionDownloadFileSerializesSizeAndData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		events := make(chan string, 3)
		transport := &transcriptTransport{writeEvents: events, steps: []transportStep{
			{write: testFileList},
			{write: testFileDownload},
			{write: "AT\r", chunks: []string{"OK\r\n"}},
		}}
		session := newTestSession(t, transport)
		data := strings.Repeat("abcd", 1024) + "ab"
		done := make(chan error, 2)
		go func() {
			file, err := session.DownloadFile(context.Background(), testRecordingName, len(data))
			if err == nil && string(file) != data {
				err = errors.New("unexpected recording data")
			}
			done <- err
		}()
		if <-events != testFileList {
			t.Fatal("expected a size query first")
		}
		go func() {
			_, err := session.Execute(context.Background(), "AT")
			done <- err
		}()
		synctest.Wait()
		transport.enqueue(fmt.Sprintf("+QFLST: \"%s\",%d\r\nOK\r\n", testRecordingName, len(data)))
		if <-events != testFileDownload {
			t.Fatal("concurrent AT command interrupted file download")
		}
		transport.enqueue("CONNECT\r\n"+data, fmt.Sprintf("\r\n+QFDWL: %d,6162\r\nOK\r\n", len(data)))
		for range 2 {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		if <-events != "AT\r" {
			t.Fatal("queued command did not resume")
		}
	})
}

func TestSessionDownloadFileRejectsInvalidRequestsBeforeTransfer(t *testing.T) {
	session := newTestSession(t, &transcriptTransport{})
	for _, name := range []string{
		"UFS:" + testRecordingName, "../" + testRecordingName, testRecordingName + "\rAT",
		"vocat_0123456789abcdeF.wav", "vocat_0123456789abcde.wav", "vocat_0123456789abcdef.amr", "*",
	} {
		if _, err := session.DownloadFile(context.Background(), name, 100); err == nil {
			t.Fatal("invalid name accepted")
		}
	}
	if _, err := session.DownloadFile(context.Background(), testRecordingName, 0); err == nil {
		t.Fatal("invalid file size limit accepted")
	}
	for _, reply := range []string{
		"ERROR", "+QFLST: \"UFS:other.wav\",1", "+QFLST: \"RAM:" + testRecordingName + "\",1",
		"+QFLST: \"" + testRecordingName + "\",0", "+QFLST: \"" + testRecordingName + "\",101",
		"+QFLST: \"" + testRecordingName + "\",9999999999999999999999999",
	} {
		transport := &transcriptTransport{steps: []transportStep{
			{write: testFileList, chunks: []string{reply + "\r\nOK\r\n"}},
		}}
		if _, err := newTestSession(t, transport).DownloadFile(context.Background(), testRecordingName, 100); err == nil {
			t.Fatal("accepted invalid file listing")
		}
	}
}

func TestSessionDownloadFileVerificationFailureAllowsNextCommand(t *testing.T) {
	for _, reply := range []string{
		"+CME ERROR: 405\r\n",
		"OK\r\n",
		"CONNECT\r\nsecret\r\nOK\r\n",
		"CONNECT\r\nsecret\r\n+QFDWL: 5,7563\r\nOK\r\n",
		"CONNECT\r\nsecret\r\n+QFDWL: 6,0000\r\nOK\r\n",
		"CONNECT\r\nsecret\r\n+QFDWL: 6,xyz\r\nOK\r\n",
		"CONNECT\r\nsecret\r\n+QFDWL: 6,7563\r\nERROR\r\n",
	} {
		transport := &transcriptTransport{steps: []transportStep{
			testListing(6),
			{write: testFileDownload, chunks: []string{reply}},
			{write: "AT+CSQ\r", chunks: []string{"+CSQ: 21,99\r\nOK\r\n"}},
		}}
		session := newTestSession(t, transport)
		got, err := session.DownloadFile(context.Background(), testRecordingName, 6)
		if got != nil || err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatal("an unverified recording escaped the session")
		}
		next, err := session.Execute(context.Background(), "AT+CSQ")
		if err != nil || next.Text() != "+CSQ: 21,99" {
			t.Fatalf("normal command after transfer failure: %v", err)
		}
	}
}

func TestSessionDownloadFileCanceledDataRemainsOpaque(t *testing.T) {
	for _, test := range []struct {
		name   string
		offset int
		expire bool
	}{
		{"cancel before CONNECT", 0, false},
		{"timeout mid-file", 14, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const wire = "CONNECT\r\n\r\n\x00 OK\r\nRING\r\n\xff\r\n+QFDWL: 15,a16f\r\nOK\r\n+QAUDRIND: 1\r\n"
				transport := &transcriptTransport{steps: []transportStep{
					testListing(15),
					{write: testFileDownload, chunks: []string{wire[:test.offset]}},
					{write: "AT+CSQ\r", chunks: []string{"+CSQ: 21,99\r\nOK\r\n"}},
				}}
				session := newTestSession(t, transport)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				done := make(chan error, 1)
				go func() {
					data, err := session.DownloadFile(ctx, testRecordingName, 15)
					if data != nil {
						t.Error("returned incomplete file")
					}
					done <- err
				}()
				synctest.Wait()
				want := context.Canceled
				if test.expire {
					want = ErrCommandTimeout
				} else {
					cancel()
				}
				if err := <-done; !errors.Is(err, want) || session.Poisoned() {
					t.Fatalf("canceled download error=%v poisoned=%t", err, session.Poisoned())
				}
				transport.enqueue(wire[test.offset:])
				result, err := session.Execute(context.Background(), "AT+CSQ")
				if err != nil || result.Text() != "+CSQ: 21,99" {
					t.Fatalf("failure after canceled transfer: %v", err)
				}
				wait, stop := context.WithTimeout(context.Background(), time.Second)
				defer stop()
				line, err := session.WaitURC(wait, func(string) bool { return true })
				if err != nil || line != "+QAUDRIND: 1" {
					t.Fatal("file bytes were treated as a notification or a real URC was lost")
				}
			})
		})
	}
}

func TestSessionDownloadFileInvalidBoundaryPoisonsSession(t *testing.T) {
	transport := &transcriptTransport{steps: []transportStep{
		testListing(2),
		{write: testFileDownload, chunks: []string{"CONNECT\r\nabextra\r\nRING\r\nOK\r\n"}},
	}}
	session := newTestSession(t, transport)
	if _, err := session.DownloadFile(context.Background(), testRecordingName, 2); err == nil || !session.Poisoned() {
		t.Fatal("accepted a misframed transfer")
	}
	if _, err := session.Execute(context.Background(), "AT"); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("reused unsynchronized modem session: %v", err)
	}
}

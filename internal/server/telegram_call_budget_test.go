package server

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"vocat/internal/modem"
)

type busyTelegramCLCCController struct {
	manualCellularCallTestController
	capability func(context.Context) (bool, error)
}

func (c busyTelegramCLCCController) SupportsCLCC(ctx context.Context, _ string) (bool, error) {
	return c.capability(ctx)
}

func TestTelegramCellularCallOperationsRespectDeadlineAndCancellation(t *testing.T) {
	for _, action := range []string{"status", "answer", "hangup"} {
		for _, canceled := range []bool{false, true} {
			t.Run(action+map[bool]string{true: "/cancel", false: "/timeout"}[canceled], func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					if canceled {
						go func() { time.Sleep(time.Second); cancel() }()
					}
					controller := busyTelegramCLCCController{
						capability: func(ctx context.Context) (bool, error) {
							<-ctx.Done()
							return true, ctx.Err()
						},
						manualCellularCallTestController: manualCellularCallTestController{
							fakeDeviceController: fakeDeviceController{atHandler: func(command string) (modem.Response, error) {
								t.Fatalf("unguarded AT command %q", command)
								return modem.Response{}, nil
							}},
							apply: func(ctx context.Context, physicalID string, index int, answer bool) error {
								if physicalID != "physical" || index != 0 || answer != (action == "answer") {
									t.Fatalf("guarded call got device %q, index %d, answer %t", physicalID, index, answer)
								}
								<-ctx.Done()
								return ctx.Err()
							},
						},
					}
					bot := &telegramBot{server: &Server{devices: controller}}
					started := time.Now()
					_, err := bot.executeSimpleCellularCallAction(ctx, "physical", action)
					want := 20 * time.Second
					if action == "status" {
						want = 8 * time.Second
					}
					wantErr := context.DeadlineExceeded
					if canceled {
						want, wantErr = time.Second, context.Canceled
					}
					if !errors.Is(err, wantErr) || time.Since(started) != want {
						t.Fatalf("elapsed=%s error=%v; want %s, %v", time.Since(started), err, want, wantErr)
					}
				})
			})
		}
	}
}

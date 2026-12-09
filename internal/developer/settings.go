package developer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"vocat/internal/exportproxy"
	"vocat/internal/httpsmode"
	"vocat/internal/store"
)

func Enabled(ctx context.Context, database *store.Store) bool {
	setting, err := database.AppSetting(ctx, EnabledSettingKey)
	if err != nil {
		return false
	}
	var document struct {
		Enabled bool `json:"enabled"`
	}
	return json.Unmarshal(setting.Value, &document) == nil && document.Enabled
}

const (
	EnabledSettingKey        = "developer.enabled"
	DeviceLimitSettingKey    = "developer.device_limit"
	SMSHourlyLimitKey        = "developer.sms_hourly_limit"
	AutoClearModemStorageKey = "sms.auto_clear_modem_storage"
	AutoDeleteOTPKey         = "sms.auto_delete_otp"
	DefaultDeviceLimit       = 5
	MaxDeviceLimit           = 10
	DefaultSMSHourlyLimit    = 10
	MaxSMSHourlyLimit        = 20

	DefaultAutoDeleteOTPTTLMinutes = 60
	MinAutoDeleteOTPTTLMinutes     = 5
	MaxAutoDeleteOTPTTLMinutes     = 43200
)

func DeviceLimit(ctx context.Context, database *store.Store, enabled bool) int {
	if !enabled {
		return DefaultDeviceLimit
	}
	setting, err := database.AppSetting(ctx, DeviceLimitSettingKey)
	if err != nil {
		return DefaultDeviceLimit
	}
	var document struct {
		Limit int `json:"limit"`
	}
	if json.Unmarshal(setting.Value, &document) != nil || document.Limit < 1 {
		return DefaultDeviceLimit
	}
	if document.Limit > MaxDeviceLimit {
		return MaxDeviceLimit
	}
	return document.Limit
}

func SetDeviceLimit(ctx context.Context, database *store.Store, limit int) error {
	if limit < 1 || limit > MaxDeviceLimit {
		return fmt.Errorf("device limit must be between 1 and %d", MaxDeviceLimit)
	}
	value, err := json.Marshal(map[string]int{"limit": limit})
	if err != nil {
		return err
	}
	return database.UpsertAppSetting(ctx, store.AppSetting{Key: DeviceLimitSettingKey, Value: value})
}

// SMSHourlyLimit is enforced regardless of developer mode. Developer mode
// only controls whether administrators can see and modify this value.
func SMSHourlyLimit(ctx context.Context, database *store.Store) int {
	setting, err := database.AppSetting(ctx, SMSHourlyLimitKey)
	if err != nil {
		return DefaultSMSHourlyLimit
	}
	var document struct {
		Limit int `json:"limit"`
	}
	if json.Unmarshal(setting.Value, &document) != nil || document.Limit < 1 {
		return DefaultSMSHourlyLimit
	}
	if document.Limit > MaxSMSHourlyLimit {
		return MaxSMSHourlyLimit
	}
	return document.Limit
}

func SetSMSHourlyLimit(ctx context.Context, database *store.Store, limit int) error {
	if limit < 1 || limit > MaxSMSHourlyLimit {
		return fmt.Errorf("SMS hourly limit must be between 1 and %d", MaxSMSHourlyLimit)
	}
	value, err := json.Marshal(map[string]int{"limit": limit})
	if err != nil {
		return err
	}
	return database.UpsertAppSetting(ctx, store.AppSetting{Key: SMSHourlyLimitKey, Value: value})
}

// AutoClearModemStorage reports whether safely archived and decoded SMS may
// have their modem SM/ME copies deleted. A missing setting is enabled so existing
// deployments start reclaiming the small ME mailbox after upgrade.
func AutoClearModemStorage(ctx context.Context, database *store.Store) bool {
	if database == nil {
		return true
	}
	setting, err := database.AppSetting(ctx, AutoClearModemStorageKey)
	if err != nil {
		return true
	}
	var document struct {
		Enabled *bool `json:"enabled"`
	}
	if json.Unmarshal(setting.Value, &document) != nil || document.Enabled == nil {
		return true
	}
	return *document.Enabled
}

func SetAutoClearModemStorage(ctx context.Context, database *store.Store, enabled bool) error {
	setting, err := autoClearModemStorageSetting(enabled)
	if err != nil {
		return err
	}
	return database.UpsertAppSetting(ctx, setting)
}

func autoClearModemStorageSetting(enabled bool) (store.AppSetting, error) {
	value, err := json.Marshal(map[string]bool{"enabled": enabled})
	return store.AppSetting{Key: AutoClearModemStorageKey, Value: value}, err
}

// AutoDeleteOTPConfig controls delayed background pruning of inbound one-time
// numeric verification SMS from SQLite history.
type AutoDeleteOTPConfig struct {
	Enabled    bool `json:"enabled"`
	TTLMinutes int  `json:"ttl_minutes"`
}

// AutoDeleteOTP uses the disabled default only when no policy has been saved.
func AutoDeleteOTP(ctx context.Context, database *store.Store) (AutoDeleteOTPConfig, error) {
	if database == nil {
		return AutoDeleteOTPConfig{}, errors.New("OTP retention settings store is unavailable")
	}
	return decodeAutoDeleteOTP(database.AppSetting(ctx, AutoDeleteOTPKey))
}

func decodeAutoDeleteOTP(setting store.AppSetting, err error) (AutoDeleteOTPConfig, error) {
	if errors.Is(err, store.ErrNotFound) {
		return AutoDeleteOTPConfig{TTLMinutes: DefaultAutoDeleteOTPTTLMinutes}, nil
	}
	if err != nil {
		return AutoDeleteOTPConfig{}, err
	}
	var stored struct {
		Enabled    *bool `json:"enabled"`
		TTLMinutes int   `json:"ttl_minutes"`
	}
	if err := json.Unmarshal(setting.Value, &stored); err != nil {
		return AutoDeleteOTPConfig{}, fmt.Errorf("decode OTP retention settings: %w", err)
	}
	if stored.Enabled == nil || stored.TTLMinutes < MinAutoDeleteOTPTTLMinutes || stored.TTLMinutes > MaxAutoDeleteOTPTTLMinutes {
		return AutoDeleteOTPConfig{}, errors.New("invalid stored OTP retention settings")
	}
	return AutoDeleteOTPConfig{Enabled: *stored.Enabled, TTLMinutes: stored.TTLMinutes}, nil
}

var ErrInvalidAutoDeleteOTPTTL = fmt.Errorf(
	"OTP retention TTL must be between %d and %d minutes",
	MinAutoDeleteOTPTTLMinutes,
	MaxAutoDeleteOTPTTLMinutes,
)

type SMSSettingsPatch struct {
	AutoClearModemStorage   *bool `json:"auto_clear_modem_storage"`
	AutoDeleteOTPEnabled    *bool `json:"auto_delete_otp_enabled"`
	AutoDeleteOTPTTLMinutes *int  `json:"auto_delete_otp_ttl_minutes"`
}

func (patch SMSSettingsPatch) UpdatesOTP() bool {
	return patch.AutoDeleteOTPEnabled != nil || patch.AutoDeleteOTPTTLMinutes != nil
}

func UpdateSMSSettings(ctx context.Context, database *store.Store, patch SMSSettingsPatch) error {
	if ttl := patch.AutoDeleteOTPTTLMinutes; ttl != nil &&
		(*ttl < MinAutoDeleteOTPTTLMinutes || *ttl > MaxAutoDeleteOTPTTLMinutes) {
		return ErrInvalidAutoDeleteOTPTTL
	}
	return database.UpdateAppSettings(ctx, func(read func(string) (store.AppSetting, error)) ([]store.AppSetting, error) {
		var values []store.AppSetting
		if patch.AutoClearModemStorage != nil {
			setting, err := autoClearModemStorageSetting(*patch.AutoClearModemStorage)
			if err != nil {
				return nil, err
			}
			values = append(values, setting)
		}
		if patch.UpdatesOTP() {
			policy, err := decodeAutoDeleteOTP(read(AutoDeleteOTPKey))
			if err != nil {
				return nil, err
			}
			if patch.AutoDeleteOTPEnabled != nil {
				policy.Enabled = *patch.AutoDeleteOTPEnabled
			}
			if patch.AutoDeleteOTPTTLMinutes != nil {
				policy.TTLMinutes = *patch.AutoDeleteOTPTTLMinutes
			}
			value, err := json.Marshal(policy)
			if err != nil {
				return nil, err
			}
			values = append(values, store.AppSetting{Key: AutoDeleteOTPKey, Value: value})
		}
		return values, nil
	})
}

// ResetExperimental restores every mutable developer-only setting. It is
// called both by `vocat develop off` and at startup whenever developer mode is
// disabled, so stale database values cannot silently remain active.
func ResetExperimental(ctx context.Context, database *store.Store) error {
	httpsValue, err := json.Marshal(map[string]bool{"enabled": false})
	if err != nil {
		return err
	}
	var resetErrors []error
	if err := database.UpsertAppSetting(ctx, store.AppSetting{Key: httpsmode.SettingKey, Value: httpsValue}); err != nil {
		resetErrors = append(resetErrors, fmt.Errorf("reset self-signed HTTPS: %w", err))
	}
	if err := SetDeviceLimit(ctx, database, DefaultDeviceLimit); err != nil {
		resetErrors = append(resetErrors, fmt.Errorf("reset device limit: %w", err))
	}
	if err := SetSMSHourlyLimit(ctx, database, DefaultSMSHourlyLimit); err != nil {
		resetErrors = append(resetErrors, fmt.Errorf("reset SMS hourly limit: %w", err))
	}
	if err := database.DeleteAppSetting(ctx, exportproxy.SettingKey); err != nil && !errors.Is(err, store.ErrNotFound) {
		resetErrors = append(resetErrors, fmt.Errorf("delete export proxy configurations: %w", err))
	}
	devices, err := database.ListDevices(ctx)
	if err != nil {
		resetErrors = append(resetErrors, fmt.Errorf("list devices while disabling roaming data: %w", err))
	} else {
		for _, device := range devices {
			if !device.NetworkEnabled {
				continue
			}
			device.NetworkEnabled = false
			if err := database.UpsertDevice(ctx, device); err != nil {
				resetErrors = append(resetErrors, fmt.Errorf("disable roaming data for device %s: %w", device.ID, err))
			}
		}
	}
	policies, err := database.ListCardPolicies(ctx)
	if err != nil {
		resetErrors = append(resetErrors, fmt.Errorf("list card policies while disabling roaming data: %w", err))
	} else {
		for _, policy := range policies {
			if !policy.NetworkEnabled {
				continue
			}
			policy.NetworkEnabled = false
			if err := database.UpsertCardPolicy(ctx, policy); err != nil {
				resetErrors = append(resetErrors, fmt.Errorf("disable roaming policy for card %s: %w", policy.ICCID, err))
			}
		}
	}
	return errors.Join(resetErrors...)
}

package installation

import (
	"errors"
	"testing"
)

func TestValidateTimeZoneRejectsSystemZoneinfoEntries(t *testing.T) {
	for _, name := range []string{
		"", "Local", "localtime", "posixrules", "Factory", "posix/UTC", "right/UTC",
		"posix/America/New_York", "right/Europe/Berlin",
		"./localtime", "./posixrules", "./Factory", "./posix/UTC", "./right/UTC",
		"America//New_York", "Etc/./UTC", "UTC/", "/UTC",
	} {
		if err := ValidateTimeZone(name); !errors.Is(err, ErrInvalidTimeZone) {
			t.Errorf("ValidateTimeZone(%q) = %v, want %v", name, err, ErrInvalidTimeZone)
		}
	}
}

func TestValidateTimeZoneAllowsIANANamesAndAliases(t *testing.T) {
	for _, name := range []string{"UTC", "US/Pacific", "America/Los_Angeles", "Europe/Kyiv", "Asia/Kathmandu", "Etc/GMT+5"} {
		if err := ValidateTimeZone(name); err != nil {
			t.Errorf("ValidateTimeZone(%q) = %v", name, err)
		}
	}
}

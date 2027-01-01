package apiconnections

import "context"

// DeviceCheck reports that the mobile device asking for a change may no longer
// write. It is asked right before every write. A change without a check is the
// browser's and keeps the browser's rules.
type DeviceCheck func(context.Context) error

func mayWrite(ctx context.Context, device []DeviceCheck) error {
	for _, check := range device {
		if err := check(ctx); err != nil {
			return err
		}
	}
	return nil
}

// tokenRequired: a device sends the token of every address it sets, so a saved
// token never goes to an address the device chose. before is the connection at
// the revision the write replaces, empty for a new one.
func tokenRequired(device []DeviceCheck, before Connection, input Input) bool {
	return len(device) != 0 && input.Token == nil && input.BaseURL != before.BaseURL
}

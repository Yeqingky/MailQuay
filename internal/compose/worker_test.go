package compose

import (
	"fmt"
	smtp "github.com/emersion/go-smtp"
	"testing"
)

func TestSMTPReplyClassification(t *testing.T) {
	for _, tc := range []struct {
		code      int
		text      string
		permanent bool
	}{
		{454, "Temporary authentication failure", false}, {530, "Login required", true}, {450, "queue id 550", false}, {556, "domain rejects mail", true},
	} {
		err := fmt.Errorf("smtp: %w", &smtp.SMTPError{Code: tc.code, Message: tc.text})
		if isPermanentSMTPError(err) != tc.permanent {
			t.Errorf("wrong classification for %v", err)
		}
	}
}

func TestDispatchWhenAllWorkersBusy(t *testing.T) {
	// No database should be needed until a worker is available.
	var service Service
	sem := make(chan struct{}, 1)
	sem <- struct{}{}
	service.dispatch(t.Context(), sem, nil)
}

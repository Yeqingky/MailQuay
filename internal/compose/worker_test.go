package compose

import (
	"fmt"
	"github.com/Yeqingky/MailQuay/internal/store/sqlcgen"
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

func TestSentCopyPolicy(t *testing.T) {
	for _, tc := range []struct {
		host, mode string
		want       bool
	}{
		{"SMTP.QQ.COM:2465", "auto", false}, {"smtp.163.com:25", "auto", false}, {"smtp.qq.com.example.com:465", "auto", true}, {"smtp.163.com:25", "append", true}, {"smtp.example.org:465", "none", false},
	} {
		if needsSentCopy(sqlcgen.Account{SmtpAddr: &tc.host, SentCopyMode: tc.mode}) != tc.want {
			t.Errorf("%s %s", tc.host, tc.mode)
		}
	}
}

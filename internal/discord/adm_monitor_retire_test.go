package discord

import (
	"context"
	"net/http"
	"net/url"
	"reflect"
	"testing"

	"github.com/bwmarrin/discordgo"
)

// f11Deleter is a monitor editor that can delete: it records every delete and answers with err.
type f11Deleter struct {
	f10MonitorEditor
	deletes [][2]string // channel, message
	err     error
}

func (d *f11Deleter) ChannelMessageDelete(channelID, messageID string) error {
	d.deletes = append(d.deletes, [2]string{channelID, messageID})
	return d.err
}

func f11RESTError(status, code int) error {
	return &discordgo.RESTError{Response: &http.Response{StatusCode: status}, Message: &discordgo.APIErrorMessage{Code: code}}
}

// F11 part 2: the one delete of a stranded monitor message. One attempt for exactly the channel
// and id given; "already gone" counts as gone; every other failure is reported and not retried.
func TestF11RetireADMMonitorMessage(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantGone bool
		wantErr  bool
	}{
		{"deleted", nil, true, false},
		{"unknown message", f11RESTError(http.StatusNotFound, discordgo.ErrCodeUnknownMessage), true, false},
		{"unknown channel", f11RESTError(http.StatusNotFound, discordgo.ErrCodeUnknownChannel), true, false},
		{"403 missing permissions", f11RESTError(http.StatusForbidden, discordgo.ErrCodeMissingPermissions), false, true},
		{"403 missing access", f11RESTError(http.StatusForbidden, discordgo.ErrCodeMissingAccess), false, true},
		{"429", f11RESTError(http.StatusTooManyRequests, 0), false, true},
		{"500", f11RESTError(http.StatusInternalServerError, 0), false, true},
		{"502", f11RESTError(http.StatusBadGateway, 0), false, true},
		{"timeout", &url.Error{Op: "Delete", URL: "discord", Err: context.DeadlineExceeded}, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := &f11Deleter{err: c.err}
			gone, err := RetireADMMonitorMessage(d, "chan-1", "msg-1")
			if gone != c.wantGone || (err != nil) != c.wantErr {
				t.Errorf("gone %v, err %v; want gone %v, error %v", gone, err, c.wantGone, c.wantErr)
			}
			if want := [][2]string{{"chan-1", "msg-1"}}; !reflect.DeepEqual(d.deletes, want) {
				t.Errorf("delete calls %v, want exactly %v", d.deletes, want)
			}
			if len(d.sent) != 0 {
				t.Errorf("posted or edited in %v, want nothing", d.sent)
			}
		})
	}
}

// Nothing is called, and the message is not reported gone, when there is nothing to address or
// the editor cannot delete.
func TestF11RetireADMMonitorMessageWithoutATarget(t *testing.T) {
	for _, target := range [][2]string{{"", "msg-1"}, {"chan-1", ""}} {
		d := &f11Deleter{}
		if gone, err := RetireADMMonitorMessage(d, target[0], target[1]); gone || err == nil || len(d.deletes) != 0 {
			t.Errorf("channel %q message %q: gone %v, err %v, calls %v; want not gone, an error and no call", target[0], target[1], gone, err, d.deletes)
		}
	}
	if gone, err := RetireADMMonitorMessage(&f10MonitorEditor{}, "chan-1", "msg-1"); gone || err == nil {
		t.Errorf("an editor that cannot delete: gone %v, err %v; want not gone and an error", gone, err)
	}
	if gone, err := RetireADMMonitorMessage(nil, "chan-1", "msg-1"); gone || err == nil {
		t.Errorf("no editor: gone %v, err %v; want not gone and an error", gone, err)
	}
}

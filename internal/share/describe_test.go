package share

import (
	"errors"
	"testing"

	"github.com/secretli/cli/internal/share/api"
)

func TestUploadErrorsInWords(t *testing.T) {
	for _, tc := range []struct {
		err  *api.Error
		want string
	}{
		{&api.Error{Status: 400, Code: "file_too_large", Message: "reworded"}, ErrTooLarge.Error()},
		{&api.Error{Status: 400, Message: "file exceeds maximum size limit"}, ErrTooLarge.Error()}, // a server from before codes
		{&api.Error{Status: 429, Code: "rate_limited", RetryAfter: "60"}, "the server is rate limiting this address; wait a minute and try again"},
		{&api.Error{Status: 429, Code: "upload_budget_spent", RetryAfter: "60"}, "this address has uploaded as much as the server takes from one for now; try again in a minute"},
		{&api.Error{Status: 429, Code: "upload_budget_spent", RetryAfter: "1201"}, "this address has uploaded as much as the server takes from one for now; try again in 21 minutes"},
		{&api.Error{Status: 429, Code: "upload_budget_spent", RetryAfter: "10800"}, "this address has uploaded as much as the server takes from one for now; try again in 3 hours"},
		{&api.Error{Status: 429, Code: "upload_budget_spent"}, "this address has uploaded as much as the server takes from one for now; try again later"},
		{&api.Error{Status: 503, Code: "storage_full", Message: "no room"}, "no room (HTTP 503)"},
	} {
		if got := describeUploadError(tc.err); got.Error() != tc.want {
			t.Errorf("%+v:\n got %q\nwant %q", tc.err, got, tc.want)
		}
	}
}

// Nobody is told to open a one-time secret again.
func TestReadErrorsInWords(t *testing.T) {
	over, lost := &api.Error{Status: 403, Code: "session_ended"}, &api.Error{Message: "connection refused"}
	for _, tc := range []struct {
		err      error
		reusable bool
		want     string
	}{
		{over, true, "the time to download it is over; open the link again"},
		{over, false, "the time to download it is over, and this one-time secret can't be opened again: ask for a new link"},
		{lost, true, "the download failed: network error: connection refused; open the link again"},
		{lost, false, "the download failed: network error: connection refused; this one-time secret can't be opened again: ask for a new link"},
		{errors.New("disk full"), false, "disk full"},
	} {
		if got := describeReadError(tc.err, &Info{Reusable: tc.reusable}); got.Error() != tc.want {
			t.Errorf("reusable %t: got %q, want %q", tc.reusable, got, tc.want)
		}
	}
}

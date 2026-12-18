package updq

import (
	"errors"
	"fmt"
	"testing"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func TestIsConflict(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{&tgbotapi.Error{Code: 409, Message: "Conflict: terminated by other getUpdates request"}, true},
		{tgbotapi.Error{Code: 409}, true},
		{fmt.Errorf("wrapped: %w", &tgbotapi.Error{Code: 409}), true},
		{&tgbotapi.Error{Code: 502}, false},
		{errors.New("dial tcp: timeout"), false},
	}
	for i, c := range cases {
		if got := isConflict(c.err); got != c.want {
			t.Errorf("case %d: isConflict(%v) = %v, want %v", i, c.err, got, c.want)
		}
	}
}

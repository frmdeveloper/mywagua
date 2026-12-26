package whatsmeow

import (
	"strconv"
	"testing"

	waBinary "github.com/polymorfa/hypermeow/binary"
	"github.com/polymorfa/hypermeow/types/events"
	waLog "github.com/polymorfa/hypermeow/util/log"
)

func TestCodePairRefreshNotification(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reference string
		manual    bool
	}{
		{"automatic", "fixture", false},
		{"manual", "fixture", true},
		{"different reference", "different", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli := &Client{Log: waLog.Noop}
			cli.phoneLinkingCache.Store(&phoneLinkingCache{pairingRef: "fixture"})
			var observed []*events.PairCodeRefresh
			cli.AddEventHandler(func(evt any) {
				if refresh, ok := evt.(*events.PairCodeRefresh); ok {
					observed = append(observed, refresh)
				}
			})
			notification := &waBinary.Node{
				Tag: "notification",
				Content: []waBinary.Node{{
					Tag:     "link_code_companion_reg",
					Attrs:   waBinary.Attrs{"stage": "refresh_code", "force_manual_refresh": strconv.FormatBool(tc.manual)},
					Content: []waBinary.Node{{Tag: "link_code_pairing_ref", Content: []byte(tc.reference)}},
				}},
			}
			err := cli.handleCodePairNotification(t.Context(), notification)
			if tc.reference != "fixture" {
				if err == nil || len(observed) != 0 {
					t.Fatalf("unrelated reference triggered a refresh: %v", err)
				}
				return
			}
			if err != nil || len(observed) != 1 || observed[0].ForceManualRefresh != tc.manual {
				t.Fatalf("refresh did not emit the expected event: %v (%d events)", err, len(observed))
			}
		})
	}
}

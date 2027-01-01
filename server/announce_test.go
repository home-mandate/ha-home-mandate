// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"sync"
	"testing"
	"testing/synctest"
)

// However many changes come while one is told, one more run follows, which sees the last of
// them; a change after the end starts anew.
func TestAnnouncementsAreToldOneAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var background sync.WaitGroup
		release := make(chan struct{})
		state, told, atOnce := 0, []int{}, 0
		a := &announcer{background: &background, tell: func() {
			if atOnce++; atOnce > 1 {
				t.Error("two at a time")
			}
			told = append(told, state)
			<-release
			atOnce--
		}}
		for range 100 {
			state++
			a.changed()
			synctest.Wait()
		}
		release <- struct{}{}
		synctest.Wait()
		if len(told) != 2 || told[0] != 1 || told[1] != 100 {
			t.Fatalf("told %v, want the first and the last of 100 changes", told)
		}
		release <- struct{}{}
		background.Wait()
		state++
		a.changed()
		release <- struct{}{}
		background.Wait()
		if len(told) != 3 || told[2] != 101 {
			t.Errorf("told %v, want the change after the end as well", told)
		}
	})
}

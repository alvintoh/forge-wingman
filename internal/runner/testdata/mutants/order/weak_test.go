package fixture

import "testing"

// TestSendRuns is the weak test: it drains the channel without reading which
// value arrived first, so swapping the two sends changes nothing it checks.
func TestSendRuns(t *testing.T) {
	ch := make(chan int, 2)
	_ = send(ch)
	<-ch
}

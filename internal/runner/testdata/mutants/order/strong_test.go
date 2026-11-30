package fixture

import "testing"

func TestSendOrder(t *testing.T) {
	ch := make(chan int, 2)
	if got := send(ch); got != 1 {
		t.Fatalf("send = %d, want 1", got)
	}
	if got := <-ch; got != 2 {
		t.Fatalf("second send = %d, want 2", got)
	}
}

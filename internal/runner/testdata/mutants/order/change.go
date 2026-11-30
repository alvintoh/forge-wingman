package fixture

func send(ch chan int) int {
	ch <- 1
	ch <- 2
	return <-ch
}

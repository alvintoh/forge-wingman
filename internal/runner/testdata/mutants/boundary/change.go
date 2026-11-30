package fixture

import "time"

func Bounds(n int, limit uint, d time.Duration, values []int) int {
	if n < 0 {
		return -1
	}
	total := n
	for i := uint(0); i < limit; i++ {
		total++
	}
	if d < 0 {
		return -2
	}
	if len(values) == 0 {
		return -3
	}
	return total + values[0]
}

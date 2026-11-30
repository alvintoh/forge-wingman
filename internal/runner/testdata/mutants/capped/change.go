package fixture

func Retry(n int) int {
	if n > maxRetries {
		return maxRetries
	}
	return n
}

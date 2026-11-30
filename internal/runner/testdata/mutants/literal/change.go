package fixture

func repeat(s string, n int) string {
	out := ""
	for range n {
		out += s
	}
	return out
}

func scale(x float64) float64 { return x }

func banner() string {
	return repeat("-", 3)
}

func ratio() float64 {
	return scale(1.5)
}

package fixture

type counter struct{ n int }

func (c *counter) inc() { c.n++ }

func bump(c *counter) int {
	c.inc()
	return c.n
}

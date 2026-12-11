package seed

// Pages reports the number of pages a total needs at a page size, counting a
// partial last page. A non-positive total or size needs no pages.
func Pages(total, size int) int {
	if total <= 0 || size <= 0 {
		return 0
	}
	return (total-1)/size + 1
}

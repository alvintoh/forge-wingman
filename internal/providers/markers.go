package providers

// Marks a model can carry until the owner sees it: a model the weekly refresh
// added, and a model whose listed price it changed.
const (
	MarkNew          = "new"
	MarkPriceChanged = "price_changed"
)

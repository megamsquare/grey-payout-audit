package cache

// QuoteCache holds the fixed FX rates. It is never written after creation, so reads need no lock.
type QuoteCache struct {
	rates map[string]float64
}

func NewQuoteCache() *QuoteCache {
	return &QuoteCache{rates: map[string]float64{
		"USD:NGN": 1580.50,
		"USD:KES": 129.25,
		"USD:GHS": 15.40,
	}}
}

func (c *QuoteCache) Get(pair string) (float64, bool) {
	rate, ok := c.rates[pair]
	return rate, ok
}

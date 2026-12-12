package assetmeta

import (
	"context"
	"fmt"
	"strings"
	"time"

	finnhub "github.com/Finnhub-Stock-API/finnhub-go/v2"
)

const (
	finnhubSymbolsExchange = "US"
	finnhubSymbolsTimeout  = 30 * time.Second
)

// fetchFromFinnhub fetches every stock symbol Finnhub lists for the US
// exchange.
func fetchFromFinnhub(ctx context.Context, apiKey string) (map[string]AssetInfo, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("finnhub api key is empty")
	}

	ctx, cancel := context.WithTimeout(ctx, finnhubSymbolsTimeout)
	defer cancel()

	cfg := finnhub.NewConfiguration()
	cfg.AddDefaultHeader("X-Finnhub-Token", apiKey)
	client := finnhub.NewAPIClient(cfg).DefaultApi

	symbols, _, err := client.StockSymbols(ctx).Exchange(finnhubSymbolsExchange).Execute()
	if err != nil {
		return nil, fmt.Errorf("failed to fetch finnhub stock symbols: %w", err)
	}

	result := make(map[string]AssetInfo, len(symbols))
	for _, s := range symbols {
		symbol := strings.ToUpper(strings.TrimSpace(s.GetSymbol()))
		if symbol == "" {
			continue
		}
		if _, exists := result[symbol]; exists {
			continue
		}
		result[symbol] = AssetInfo{
			Symbol:   symbol,
			FullName: strings.TrimSpace(s.GetDescription()),
		}
	}

	return result, nil
}

package assetmeta

import "strings"

// SymbolIcons follows the wire convention: single instruments (equities,
// indices) use LogoURL; pairs (forex, metals, crypto) use Base/Quote.
type SymbolIcons struct {
	LogoURL   string
	BaseIcon  string
	QuoteIcon string
}

type IconResolver struct {
	mem      *MemoryProvider
	profiles *ProfileProvider
}

func NewIconResolver(mem *MemoryProvider, profiles *ProfileProvider) *IconResolver {
	return &IconResolver{mem: mem, profiles: profiles}
}

var fiatCodes = map[string]bool{
	"USD": true, "EUR": true, "GBP": true, "JPY": true,
	"AUD": true, "CAD": true, "CHF": true, "NZD": true,
}

// IsFiat reports whether code is a fiat currency. CoinGecko has coins named
// "USD", so fiat must be checked before any crypto lookup.
func IsFiat(code string) bool { return fiatCodes[strings.ToUpper(code)] }

// AssetIcon returns the icon for one side of a pair: a flag for fiat,
// a coin icon for crypto.
func (r *IconResolver) AssetIcon(sym string) string {
	sym = strings.ToUpper(strings.TrimSpace(sym))
	if IsFiat(sym) {
		return CurrencyFlagURL(sym)
	}
	if info, ok := r.mem.GetAssetInfo(sym); ok {
		return info.Icon
	}
	return ""
}

var listingFlag = map[string]string{
	"HK": "hk", "BE": "be", "FR": "fr", "PT": "pt", "ES": "es", "AT": "at",
	"CH": "ch", "DK": "dk", "NO": "no", "SE": "se", "FI": "fi", "IE": "ie",
	"AU": "au", "DE": "de", "GB": "gb", "NL": "nl", "KR": "kr", "CN": "cn", "IN": "in",
	"EU": "eu", "AD": "ae",
}

var indexFlag = map[string]string{
	"aus200": "au", "eustx50": "eu", "fra40": "fr", "ger40": "de", "hk50": "hk",
	"jpn225": "jp", "spa35": "es", "uk100": "gb", "us30": "us", "us500": "us",
	"nas100": "us", "us2000": "us", "us400": "us", "vix": "us", "cn50": "cn",
	"sci25": "sg", "ca60": "ca", "chinah": "hk", "hstech": "hk", "neth25": "nl",
	"swi20": "ch", "twn": "tw",
	"australia 200": "au", "germany 40": "de", "japan 225": "jp", "uk 100": "gb",
	"us tech 100": "us", "wall street 30": "us", "europe 50": "eu",
	"hong kong 50": "hk", "france 40": "fr", "us sp 500": "us",
	"china h shares": "hk", "us mid cap 400": "us", "netherlands 25": "nl",
	"us small cap 2000": "us", "swiss 20": "ch", "spain 35": "es",
	"vixusd": "us", "dxyusd": "us",
}

var cryptoQuotes = []string{"USDT", "USDC", "USD", "EUR", "GBP", "AUD", "JPY", "BTC", "ETH", "LTC"}

var cryptoAlias = map[string]string{
	"AAV": "AAVE", "FLO": "FLOKI", "NER": "NEAR", "OND": "ONDO", "SHB": "SHIB",
	"BNK": "BONK", "DSH": "DASH", "IOT": "IOTA", "LNK": "LINK",
}

func flagURL(cc string) string { return flagCDN + "/w80/" + cc + ".png" }

func (r *IconResolver) ForCTrader(abbr, assetClass string) SymbolIcons {
	c := strings.ToLower(assetClass)
	switch {
	case strings.HasPrefix(c, "forex") && len(abbr) == 6:
		return SymbolIcons{BaseIcon: CurrencyFlagURL(abbr[:3]), QuoteIcon: CurrencyFlagURL(abbr[3:])}

	case strings.HasPrefix(c, "metal") && len(abbr) == 6:
		return SymbolIcons{QuoteIcon: CurrencyFlagURL(abbr[3:])}

	case strings.HasPrefix(c, "crypto"):
		base, quote := r.splitCryptoPair(abbr)
		return SymbolIcons{BaseIcon: r.AssetIcon(base), QuoteIcon: r.AssetIcon(quote)}

	case strings.HasPrefix(c, "indices"), strings.HasPrefix(c, "index"):
		if cc, ok := indexFlag[strings.ToLower(abbr)]; ok {
			return SymbolIcons{LogoURL: flagURL(cc)}
		}

	case strings.Contains(c, "equities"), strings.HasPrefix(c, "etfs"):
		ticker, country := splitCTraderTicker(abbr)
		if country == "" {
			country = countryFromClass(c)
		}
		if country == "US" {
			ticker = strings.ReplaceAll(ticker, "-", ".") // BF-B -> BF.B
			if r.profiles != nil {
				if p, ok := r.profiles.GetCachedProfile(ticker); ok {
					return SymbolIcons{LogoURL: p.LogoURL()}
				}
			}
			return SymbolIcons{} // not warmed yet, or an ETF
		}
		if cc, ok := listingFlag[country]; ok {
			return SymbolIcons{LogoURL: flagURL(cc)}
		}
	}
	return SymbolIcons{}
}

// "equities us" -> "US"; "etfs us" -> "US"; "equities adx" -> "AD"; "equities eu" -> "EU"
func countryFromClass(lowerClass string) string {
	f := strings.Fields(lowerClass)
	if len(f) == 0 {
		return ""
	}
	switch f[len(f)-1] {
	case "us":
		return "US"
	case "eu":
		return "EU"
	case "adx":
		return "AD"
	}
	return ""
}

// Picks the split whose base is a known coin, so "BTCETH" -> (BTC, ETH).
func (r *IconResolver) splitCryptoPair(abbr string) (base, quote string) {
	var firstB, firstQ string
	for _, q := range cryptoQuotes {
		if len(abbr) <= len(q) || !strings.HasSuffix(abbr, q) {
			continue
		}
		b := strings.TrimSuffix(abbr, q)
		if a, ok := cryptoAlias[b]; ok {
			b = a
		}
		if _, ok := r.mem.GetAssetInfo(b); ok {
			return b, q
		}
		if firstB == "" {
			firstB, firstQ = b, q
		}
	}
	if firstB != "" {
		return firstB, firstQ
	}
	return abbr, ""
}

func splitCTraderTicker(abbr string) (ticker, country string) {
	t := abbr
	for _, suf := range []string{"-24", "-PERP"} {
		t = strings.TrimSuffix(t, suf)
	}
	if i := strings.LastIndex(t, "."); i > 0 && len(t)-i-1 == 2 {
		return t[:i], strings.ToUpper(t[i+1:])
	}
	return t, ""
}

package assetmeta

import "strings"

const flagCDN = "https://flagcdn.com"

// Currency code -> flag code, only where the first two letters of the
// currency code are not the ISO country code.
var currencyFlagOverrides = map[string]string{
	"EUR": "eu",
	"ANG": "cw", // Netherlands Antillean guilder -> Curaçao
	"XAF": "cm", // Central African CFA franc -> Cameroon (arbitrary pick)
	"XOF": "sn", // West African CFA franc -> Senegal (arbitrary pick)
	"XCD": "ag", // East Caribbean dollar -> Antigua & Barbuda (arbitrary pick)
	"XPF": "pf",
	"CNH": "cn", // offshore yuan
}

var noFlag = map[string]bool{
	"XAU": true, "XAG": true, "XPT": true, "XPD": true, // metals
	"XDR": true,
}

// CurrencyFlagURL returns a flag image URL for an ISO 4217 code, or "" if
// there is no sensible flag (metals, crypto, unknown codes).
func CurrencyFlagURL(code string) string {
	code = strings.ToUpper(strings.TrimSpace(code))
	if len(code) != 3 || noFlag[code] {
		return ""
	}
	cc, ok := currencyFlagOverrides[code]
	if !ok {
		cc = strings.ToLower(code[:2])
	}
	return flagURL(cc)
}

package assetmeta

type AssetInfo struct {
	Symbol   string `json:"symbol"`
	FullName string `json:"full_name"`
	Icon     string `json:"icon"`
}

type Provider interface {
	GetAssetInfo(symbol string) (AssetInfo, bool)
}

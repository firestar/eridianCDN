package acmedns

// Every adapter edits records (card D3).
var (
	_ recordAPI = (*cloudflare)(nil)
	_ recordAPI = (*route53)(nil)
	_ recordAPI = (*azureDNS)(nil)
	_ recordAPI = (*googleDNS)(nil)
	_ recordAPI = (*rfc2136)(nil)
)

package controller

// DonateEntry is one crypto address the project accepts donations on.
type DonateEntry struct {
	// Chain is the ticker + network as the README writes it ("USDT-TRC20").
	Chain string
	// Address is the receiving address, shown verbatim and copied verbatim.
	Address string
}

// donateAddresses mirrors the "## Donate" section of README.md, in the same
// order. It is duplicated rather than parsed because README.md sits outside
// this package and go:embed cannot reach a parent directory — so the copy is
// pinned by TestDonateAddressesMatchReadme, which fails the build if the two
// ever drift. Edit the README and this list together; the test names the diff.
//
// USDT ONLY. Every entry names the ASSET first ("USDT-TRC20"), because a bare
// network label ("TRON") points at the same wallet while inviting the donor to
// send the native coin instead of the token the panel accepts. The TRC20 wallet
// is still reachable — as USDT-TRC20 — so nothing is lost by dropping the bare
// label, and a donor can no longer pick the wrong asset.
var donateAddresses = []DonateEntry{
	{"USDT-BEP20", "0xC26dbBB64eA5AD8BfF1cFa6063eEC2660bD8167d"},
	{"USDT-TRC20", "TPdzJd2N13ziufwsYtroD5GsWPJ5ca65bC"},
	{"USDT-ERC20", "0xC26dbBB64eA5AD8BfF1cFa6063eEC2660bD8167d"},
}

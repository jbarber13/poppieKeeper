// Package all links every issuer module into a binary. Entry points that
// resolve v2 chains import it for its side effects.
package all

import (
	_ "github.com/oku-trade/poppie/pkg/issuers/reality"
	_ "github.com/oku-trade/poppie/pkg/issuers/xstocks"
)

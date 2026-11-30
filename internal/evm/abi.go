package evm

import "github.com/filecoin-project/rhizome/internal/chainevidence"

var (
	combinedArgs = chainevidence.MustArguments("bytes", "bytes")
	createArgs   = chainevidence.MustArguments("address", "uint256", "string[]", "string[]", "bytes")
	addArgs      = chainevidence.MustArguments("uint256", "string[][]", "string[][]", "bytes")
)

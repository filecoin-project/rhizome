package evm

import "github.com/filecoin-project/rhizome/internal/chainevidence"

// Only the entry points and evidence used by this adapter are kept here. In
// particular, PDP addPieces uses a listener only for the dataset-zero sentinel.
var pdpABI = chainevidence.MustABI(`[
  {"type":"function","name":"addPieces","stateMutability":"payable","inputs":[{"type":"uint256"},{"type":"address"},{"type":"tuple[]","components":[{"name":"data","type":"bytes"}]},{"type":"bytes"}],"outputs":[{"type":"uint256"}]},
  {"type":"function","name":"getDataSetListener","inputs":[{"type":"uint256"}],"outputs":[{"type":"address"}]},
  {"type":"error","name":"DataSetNotLive","inputs":[]},
  {"type":"function","name":"FIL_CLEANUP_DEPOSIT","inputs":[],"outputs":[{"type":"uint256"}]},
  {"type":"event","name":"DataSetCreated","inputs":[{"name":"setId","type":"uint256","indexed":true},{"name":"storageProvider","type":"address","indexed":true}]},
  {"type":"event","name":"PiecesAdded","inputs":[{"name":"setId","type":"uint256","indexed":true},{"name":"pieceIds","type":"uint256[]"},{"name":"pieceCids","type":"tuple[]","components":[{"name":"data","type":"bytes"}]}]},
  {"type":"event","name":"PiecesAddedV2","inputs":[{"name":"setId","type":"uint256","indexed":true},{"name":"firstPieceId","type":"uint256"},{"name":"pieceCids","type":"tuple[]","components":[{"name":"header","type":"bytes32"},{"name":"root","type":"bytes32"}]}]}
]`)

var fwssABI = chainevidence.MustABI(`[
  {"type":"function","name":"getDataSet","inputs":[{"type":"uint256"}],"outputs":[{"type":"uint256"},{"type":"uint256"},{"type":"uint256"},{"type":"address"},{"type":"address"},{"type":"address"},{"type":"uint256"},{"type":"uint256"},{"type":"uint256"},{"type":"uint256"},{"type":"uint96"},{"type":"uint96"},{"type":"uint256"}]},
  {"type":"event","name":"DataSetCreated","inputs":[{"name":"dataSetId","type":"uint256","indexed":true},{"name":"providerId","type":"uint256","indexed":true},{"name":"pdpRailId","type":"uint256"},{"name":"cacheMissRailId","type":"uint256"},{"name":"cdnRailId","type":"uint256"},{"name":"payer","type":"address"},{"name":"serviceProvider","type":"address"},{"name":"payee","type":"address"},{"name":"metadataKeys","type":"string[]"},{"name":"metadataValues","type":"string[]"}]},
  {"type":"event","name":"PieceAdded","inputs":[{"name":"dataSetId","type":"uint256","indexed":true},{"name":"pieceId","type":"uint256","indexed":true},{"name":"pieceCid","type":"tuple","components":[{"name":"data","type":"bytes"}]},{"name":"keys","type":"string[]"},{"name":"values","type":"string[]"}]}
]`)

var (
	combinedArgs = chainevidence.MustArguments("bytes", "bytes")
	createArgs   = chainevidence.MustArguments("address", "uint256", "string[]", "string[]", "bytes")
	addArgs      = chainevidence.MustArguments("uint256", "string[][]", "string[][]", "bytes")
)

type pieceCID struct{ Data []byte }

type packedCID struct {
	Header [32]byte
	Root [32]byte
}

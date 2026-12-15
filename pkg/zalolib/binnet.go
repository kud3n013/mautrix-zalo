package zalolib

// BinNet tag numbers from native/addons/db-cross-v4/src/binnet.rs.
// The desktop parser tries both endians and then casts several i64 fields
// through f64. This package records the tags and does not decode or encode.
const (
	BinNetProperty    uint32 = 0x05
	BinNetAttachments uint32 = 0x06
	BinNetQuote       uint32 = 0x07
	BinNetMentions    uint32 = 0x08
	BinNetQuoteStatus uint32 = 0x09
	BinNetDataSource  uint32 = 0x0a
	BinNetDataContent uint32 = 0x0b

	BinNetPropSize    uint32 = 0x1e
	BinNetPropSubType uint32 = 0x1f
	BinNetPropType    uint32 = 0x20
	BinNetPropExt     uint32 = 0x21
	BinNetPropColor   uint32 = 0x22

	BinNetAttachType        uint32 = 0x28
	BinNetAttachCatID       uint32 = 0x29
	BinNetAttachID          uint32 = 0x2a
	BinNetAttachExtInfo     uint32 = 0x2b
	BinNetAttachChildNumber uint32 = 0x2c
	BinNetAttachAction      uint32 = 0x2d
	BinNetAttachParams      uint32 = 0x2e
	BinNetAttachTitle       uint32 = 0x2f
	BinNetAttachHref        uint32 = 0x30
	BinNetAttachThumb       uint32 = 0x31
	BinNetAttachDescription uint32 = 0x32
	BinNetAttachSize        uint32 = 0x33
	BinNetAttachExt         uint32 = 0x34
	BinNetAttachSubType     uint32 = 0x35
	BinNetAttachColor       uint32 = 0x36
	BinNetAttachProperty    uint32 = 0x37
	BinNetAttachDataSource  uint32 = 0x40
	BinNetAttachData        uint32 = 0x41
	BinNetAttachDataExtra   uint32 = 0x42
	BinNetAttachThumbURL    uint32 = 0x43
	BinNetAttachOriginalURL uint32 = 0x44

	BinNetQuoteOwnerID     uint32 = 0x50
	BinNetQuoteCliMsgID    uint32 = 0x51
	BinNetQuoteGlobalMsgID uint32 = 0x52
	BinNetQuoteCliMsgType  uint32 = 0x53
	BinNetQuoteTS          uint32 = 0x54
	BinNetQuoteTTL         uint32 = 0x55
	BinNetQuoteMsg         uint32 = 0x56
	BinNetQuoteAttach      uint32 = 0x57
	BinNetQuoteStatusText  uint32 = 0x58
	BinNetQuoteFromD       uint32 = 0x5a

	BinNetMentionUID  uint32 = 0x65
	BinNetMentionPos  uint32 = 0x66
	BinNetMentionLen  uint32 = 0x67
	BinNetMentionType uint32 = 0x68
)

// DecodeBinNet refuses to parse. A decoder that cast ids through float64
// would drop messages above 2^53. Tag constants above are the whole
// implementation.
func DecodeBinNet(_ []byte) error {
	return unsupported("binnet decode")
}

// EncodeBinNet refuses to serialize. The desktop addon is decode-only.
func EncodeBinNet(_ []byte) error {
	return unsupported("binnet encode")
}

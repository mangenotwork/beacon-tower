package udp

// commandCode 是线格式中的 1 字节指令类型。
// 指令码属于内部协议细节，不对外导出（PLAN.md C13）。
type commandCode uint8

const (
	commandConnect   commandCode = 0x0 // 首次连接，携带连接码
	commandPut       commandCode = 0x1 // 客户端上报数据（需要服务端 ACK）
	commandReply     commandCode = 0x2 // 应答包：ACK / Get 响应 / 连接应答
	commandHeartbeat commandCode = 0x3 // 心跳（保活 + 会话确认）
	commandNotice    commandCode = 0x4 // 服务端下发通知（需要客户端 ACK）
	commandGet       commandCode = 0x5 // 请求-响应（双端可发起）
)

func (c commandCode) String() string {
	switch c {
	case commandConnect:
		return "connect"
	case commandPut:
		return "put"
	case commandReply:
		return "reply"
	case commandHeartbeat:
		return "heartbeat"
	case commandNotice:
		return "notice"
	case commandGet:
		return "get"
	default:
		return "unknown"
	}
}

// 应答状态码。
const (
	stateCodeOK       uint8 = 0 // 成功
	stateCodeAuthFail uint8 = 1 // 认证失败（会话不存在 / 验签失败 / 连接码错误）
	stateCodeBadReq   uint8 = 2 // 请求格式或业务层错误
)

// 包头内的 flags 位定义。包头固定 15 字节：
//
//	0        : command
//	1..7     : name（7 字节，空格补位）
//	8..11    : counter（uint32 小端，发送方单调递增；握手包固定 0）
//	12       : flags（bit0 = bootstrap 握手包）
//	13..14   : reserved（必须为 0）
//	15..     : 负载（bootstrap 包以 8 字节随机盐开头，然后是 AEAD 密文+16 字节 tag）
const (
	wireHeaderSize    = 15
	wireFlagBootstrap = 0x01
	wireFlagMask      = wireFlagBootstrap
	wireSaltSize      = 8
	wireTagSize       = 16 // AES-GCM 认证标签长度
	wireKeySize       = 32 // AES-256 密钥长度
)

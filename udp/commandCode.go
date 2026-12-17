package udp

// commandCode 是线格式中的 1 字节指令类型（内部协议细节，不导出，PLAN.md C13）。
type commandCode uint8

const (
	commandConnect   commandCode = 0x0 // 首次连接，携带连接码 + client nonce
	commandPut       commandCode = 0x1 // 客户端上报数据（需要服务端 ACK）
	commandReply     commandCode = 0x2 // 应答包：ACK / Get 响应 / 连接应答 / Ping 回包
	commandHeartbeat commandCode = 0x3 // 心跳（保活）
	commandNotice    commandCode = 0x4 // 服务端下发通知（需要客户端 ACK）
	commandGet       commandCode = 0x5 // 请求-响应（双端可发起）
	commandPing      commandCode = 0x6 // 空包探测，服务端立即回包用于测 RTT（DX-07）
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
	case commandPing:
		return "ping"
	default:
		return "unknown"
	}
}

// 应答状态码（对外导出，DX-03）。语义：
//   - StatusOK：成功；
//   - StatusAuthFail：认证失败（会话不存在 / 验签失败 / 连接码错误）；
//   - StatusBadRequest：请求格式或业务层参数错误（例如 label 未注册）；
//   - StatusHandlerError：业务处理器返回 error（Put handler 返回非 nil 时使用）。
type StatusCode uint8

const (
	StatusOK           StatusCode = 0
	StatusAuthFail     StatusCode = 1
	StatusBadRequest   StatusCode = 2
	StatusHandlerError StatusCode = 3
)

func (c StatusCode) String() string {
	switch c {
	case StatusOK:
		return "ok"
	case StatusAuthFail:
		return "auth_failed"
	case StatusBadRequest:
		return "bad_request"
	case StatusHandlerError:
		return "handler_error"
	default:
		return "unknown"
	}
}

// HandlerCode 是 Get 处理器的业务返回码约定（DX-03）：0 表示成功；其余码由业务自定义，
// 建议使用以下预定义值，客户端可通过 *RemoteError 拿到原始值。
const (
	HandlerOK         = 0
	HandlerBadRequest = 1
	HandlerNotFound   = 2
)

// 内部线格式沿用 uint8 状态码。
const (
	stateCodeOK         uint8 = uint8(StatusOK)
	stateCodeAuthFail   uint8 = uint8(StatusAuthFail)
	stateCodeBadReq     uint8 = uint8(StatusBadRequest)
	stateCodeHandlerErr uint8 = uint8(StatusHandlerError)
)

// 线格式 v2（PLAN.md REL-05）：包头固定 30 字节。
//
//	偏移   宽度  字段
//	0..1   2     magic（固定 0xB7EC，拒绝非本协议数据报）
//	2      1     version（固定 2）
//	3      1     command
//	4      1     flags（bit0=bootstrap 握手包，bit1=分片消息）
//	5..11  7     name（不足空格补位）
//	12..15 4     counter（uint32 小端，发送方单调递增；握手包为 0）
//	16..17 2     payloadLen（包头之后的字节数，用于校验截断/拼接）
//	18..19 2     fragIndex（从 0 开始）
//	20..21 2     fragTotal（分片总数，1 表示不分片）
//	22..29 8     msgID（uint64 小端；会话包必须 >0，握手包为 0）
//
// 紧跟包头的是负载；bootstrap 包以 8 字节随机盐开头，随后是 AES-GCM 密文+16B tag。
const (
	wireMagic          uint16 = 0xB7EC
	wireVersion        uint8  = 2
	wireNameSize              = 7
	wireHeaderSize            = 30
	wireFlagBootstrap         = 0x01
	wireFlagFragmented        = 0x02
	wireFlagMask              = wireFlagBootstrap | wireFlagFragmented
	wireSaltSize              = 8
	wireTagSize               = 16 // AES-GCM 认证标签长度
	wireKeySize               = 32 // AES-256 密钥长度
)

package udp

import "errors"

// 对外可判定的错误（errors.Is 友好）。
// 内部错误信息只描述问题，不包含密钥、连接码等凭据（PLAN.md C5/C15）。
var (
	// ErrInvalidArgument 参数非法。
	ErrInvalidArgument = errors.New("beacon-tower: invalid argument")
	// ErrInvalidName 名称非法（空、超过 7 字节或包含 '@'）。
	ErrInvalidName = errors.New("beacon-tower: invalid name")
	// ErrInvalidSecret 密钥非法（至少 16 字节，SEC-02）。
	ErrInvalidSecret = errors.New("beacon-tower: invalid secret")
	// ErrInvalidConnectCode 连接码为空。
	ErrInvalidConnectCode = errors.New("beacon-tower: invalid connect code")
	// ErrPacketTooLarge 编码后的数据报超过 maxDatagram，拒绝发送（PLAN.md C 超长包静默发送）。
	ErrPacketTooLarge = errors.New("beacon-tower: packet too large")
	// ErrMalformedPacket 包格式非法（长度不足、保留位非 0、负载无法解析）。
	ErrMalformedPacket = errors.New("beacon-tower: malformed packet")
	// ErrAuthFailed 认证失败（AEAD 校验失败、会话不存在、连接码错误）。
	ErrAuthFailed = errors.New("beacon-tower: authentication failed")
	// ErrUnknownCommand 未知指令。
	ErrUnknownCommand = errors.New("beacon-tower: unknown command")
	// ErrNotConnected 当前未建立会话（客户端不再阻塞等待，而是快速失败）。
	ErrNotConnected = errors.New("beacon-tower: not connected")
	// ErrTimeout 等待应答超时。
	ErrTimeout = errors.New("beacon-tower: timeout")
	// ErrClosed 实例已停止或正在停止。
	ErrClosed = errors.New("beacon-tower: closed")
	// ErrNotFound 未找到目标（服务端下发时客户端不在线）。
	ErrNotFound = errors.New("beacon-tower: not found")
	// ErrHandlerExists 同一 label 的处理器已注册（替换旧的 panic 行为）。
	ErrHandlerExists = errors.New("beacon-tower: handler already registered")
	// ErrEmptyPayload 空负载（仅允许握手/心跳使用空负载，其它指令要求非空）。
	ErrEmptyPayload = errors.New("beacon-tower: empty payload")
	// ErrBacklogFull 积压队列达到上限且无法继续落盘/入队。
	ErrBacklogFull = errors.New("beacon-tower: backlog is full")
	// ErrBacklogClosed 积压队列已关闭。
	ErrBacklogClosed = errors.New("beacon-tower: backlog is closed")
	// ErrPersistence 积压持久化失败（磁盘不可写、超过文件上限等）。
	ErrPersistence = errors.New("beacon-tower: persistence error")
	// ErrRemoteError 对端返回了非成功状态码。
	ErrRemoteError = errors.New("beacon-tower: remote error")
	// ErrNoticePartial Notice 广播只送达部分目标。
	ErrNoticePartial = errors.New("beacon-tower: notice partially delivered")
	// ErrNotStarted 实例尚未 Start。
	ErrNotStarted = errors.New("beacon-tower: not started")
	// ErrMessageTooLarge 单条消息编码后超过 maxMessage（可配置，默认 64 KiB）。
	ErrMessageTooLarge = errors.New("beacon-tower: message too large")
	// ErrVersionMismatch 线格式版本不匹配（对端使用了不同的协议版本）。
	ErrVersionMismatch = errors.New("beacon-tower: wire version mismatch")
	// ErrInsecureDefaults 使用默认连接码/密钥且未显式允许（SEC-02：不安全默认必须失败）。
	ErrInsecureDefaults = errors.New("beacon-tower: insecure default credentials; set WithConnectCode and WithSecret explicitly (development only: WithInsecureDefaults(true))")
	// ErrRateLimited 预留：服务端内部限速丢弃不对外返回，仅用于统计/测试断言。
	ErrRateLimited = errors.New("beacon-tower: rate limited")
)

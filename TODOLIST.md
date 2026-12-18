
v1.0.0 后续迭代重点在 tcp的设计和实现上 
v1.0.1 设计tcp并实现  
参考：
- &#9745; [tcp] 设计tcp -> **已决策不实现（TRANS-01）**：`tcp/` 空壳已移除，理由与重新引入条件见 [docs/design-transport.md](./docs/design-transport.md)

v1.0.0 之前 udp的设计和实现
- &#9745; [udp]  连接机制    
- &#9745; [udp] 下发签名    
- &#9745; [udp] 签名认证    
- &#9745; [udp] des加密解密 
- &#9745; [udp] gzip压缩数据  
- &#9745; [udp] 提供交互方法 
- &#9745; [udp] 心跳与时间轮机制
- &#9745; [udp] 数据传输确认交互 
- &#9745; [udp] s端确认c端是否在线
- &#9745; [udp] 数据积压机制
- &#9745; [udp] 数据重传机制 
- &#9745; [udp] 积压数据持久化 
- &#9745; [udp] client put场景设计 
- &#9745; [udp] client get场景设计 
- &#9745; [udp] servers notice场景设计 
- &#9745; [udp] servers get场景设计 
- &#9745; [udp] 移除三方包，自定义日志 
- &#9745; [udp] 测试
- &#9745; [udp] 文档
- &#9745; [整体] 打包 v0.0.1
- &#9745; [udp] 实例编写
- &#9745; [udp] 实际应用 -> https://github.com/mangenotwork/website-monitor
- &#9745; [udp] S端PUT方法增加一个ClientInfo,用于PUT可知client
- &#9745; [整体] 打包 v0.0.2
- &#9745; [udp] S端设计一个Set应答，场景如收到C端的PUT可直接Set(作用于get,notice)  -> v1.0.0 `Servers.Set(ClientInfo, ...)`
- &#9745; [udp] S端Get可以直接针对ClientInfo下发数据 -> v1.0.0 `Servers.GetFromClient/GetFromClientTimeout/GetFromClientContext`
- &#9745; [udp] Ping包设计，该Ping工具并不向主机发送ICMP请求，而是向服务器发送一个空udp请求,然后获得反馈 -> v1.0.0 `Client.Ping/PingTimeout/PingContext`（`commandPing=0x6`）


## 其他设计

- 传输抽象层：**已决策暂不做（TRANS-02）**，见 [docs/design-transport.md](./docs/design-transport.md)
- 后续需求以 [PLAN.md](./PLAN.md) §4 需求清单为准（REL / SEC / DX / PERF / OBS / ENG / TRANS 分组）。
- 版本号统一由仓库根 [VERSION](./VERSION) 管理，当前 **v1.0.0**；变更流程见 [README.md](./README.md)「版本策略」与 [PLAN.md](./PLAN.md) §19。

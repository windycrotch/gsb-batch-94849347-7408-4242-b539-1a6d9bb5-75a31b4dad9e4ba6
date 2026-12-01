# 直播服务：推流重连 / 观众积压 / 超时清理 协同修复说明

## 1. 背景与原有缺陷

三条真实入口：

- **RTMP 推流**：`rtmp.Server.handleConn` → `RtmpStream.HandleReader`（发布者）
- **HTTP-FLV / RTMP 拉流**：`httpflv.Server.handleConn`、RTMP play 分支 → `RtmpStream.HandleWriter`（观众）
- **流存活清理**：`RtmpStream.CheckAlive` 协程

原实现存在的问题（与现象一一对应）：

| 现象 | 根因 |
| --- | --- |
| 推流重连后老观众花屏/黑屏，新观众拿不到可解码画面 | 重连时虽新建 `Stream` 并迁移观众，但迁移的观众没有被重置「已初始化」状态，新流不会重发 sequence header/关键帧；`cache`、`GopCache`、`SpecialCache` 也无锁，新旧传输协程并发访问产生数据竞争 |
| 旧推流者数据混进新流 | 旧传输协程通过 `s.r.Close()` 被动退出，与流对象替换之间没有同步；替换窗口内旧协程仍可能向已迁移的观众写旧包 |
| 积压丢包后画面永久卡住 | `DropPacket` 一边从队列取包一边按 `len(queue)` 条件回塞，逻辑自相矛盾，可能把唯一的关键帧/配置也丢掉；队列满时写协程还会永久阻塞 |
| 超时观众残留在流里，流迟迟不回收 | `CheckAlive` 关闭观众后依赖 `IterBuffered` 快照移除，时序脆弱；HTTP-FLV 的 `Wait()` 只 `select` 一个永不关闭的通道，请求结束后写端不从流里摘除 |
| 向已关闭队列写入 / 重复关闭 panic | `packetQueue` 被 `close()`，而 `Write` 与 `Close` 在不同协程并发；`closed` 为裸 bool，无锁、无 `sync.Once`，可重复 `close` |

## 2. 修复设计

### 2.1 流与传输（`protocol/rtmp/stream.go`，重写）

- **推流重连（发布者替换）**：同一 stream key 遇到不同 UID 的发布者时
  1. 新建一个全新的 `Stream`（全新的 `cache`，杜绝新旧配置/帧混淆）；
  2. `AdoptWriters` 把老观众迁移到新流，并对每个观众 `resetInited()` + `CalcBaseTimestamp()`；
  3. 原子替换 map 中的流对象；
  4. `StopTransport` 关闭旧发布者连接，并 `waitStopped()` **等待旧传输协程彻底退出**后再返回——旧协程此后不可能再碰到任何观众，旧数据无法混入新流；
  5. 新流首个包到达时，迁移观众通过 `cache.Send` 重新收到 `metadata → 视频 sequence header(SPS/PPS) → 音频 sequence header → 最近一个 GOP(关键帧开头)`，老观众与新加入观众都从可解码位置继续。
- **观众加入/离开**：`HandleWriter` 用 key 级互斥串行化，加入后再复查 map 中的流对象，解决「查询与加入之间流被重连替换」的窗口；`RemoveWriter` 提供主动摘除，HTTP-FLV 请求返回、RTMP 连接读失败时立即从流中移除，不必等超时。
- **传输协程**：`transport()` 每次循环在锁内读取 `reader/isStart`；读失败即退出并经 `done` 通道通告；`onTransportExit` 关闭 HTTP-FLV 类（`Inter=true`）请求型观众，保留 RTMP 观众以便快速重连续看。
- **清理协程**：`CheckAlive` 关闭超时发布者/观众，写端通过 `closeAndRemove` 用 map `Pop` 保证「只关闭一次」；存活计数为 0 时，先确认 map 里登记的仍是该流对象才回收（避免回收掉重连刚换上的新流）。回收后同名 key 可再次正常推流建立。

### 2.2 积压丢弃策略（`rtmp.PrunePacketQueue`，RTMP 与 HTTP-FLV 共用）

- 队列达到高水位时，**一次性排空再筛选回塞**，不再边取边塞；
- 回塞只保留解码必需包：视频 sequence header、视频关键帧、AAC 音频 sequence header（`mustKeepPacket`）；
- 回塞数量受 `pruneKeepWatermark`（队列容量一半）限制，且全部使用非阻塞发送，绝不死锁；
- 因为始终保留配置与至少一个关键帧，丢包后下一个关键帧即可恢复，**不会永久卡屏**。

### 2.3 写端并发安全（`rtmp.VirWriter`、`httpflv.FLVWriter`，重写）

- **队列永不 `close`**：关停通过 `doneChan/closedChan` 广播，`Write` 用 `select` 同时监听「关停信号」与「入队」，彻底消除向已关闭 channel 写入的 panic；
- `closeOnce sync.Once` 保证重复 `Close` 幂等，连接只会关闭一次；
- `closed` 标志由 `closeMu` 读写锁保护；
- HTTP-FLV 的 `Wait()` 改为 `<-closedChan`，请求结束路径上 `Close` + `RtmpStream.RemoveWriter` 双保险释放写端。

### 2.4 缓存并发安全（`protocol/rtmp/cache/`）

重连后新传输协程写缓存与老协程收尾、观众初始化读缓存会并发，因此：

- `SpecialCache`：`sync.RWMutex` 保护单包配置；
- `GopCache`：`sync.RWMutex` 保护 GOP 环形数组。

### 2.5 时间基与 HTTP 响应写入的并发保护（竞态检测驱动）

在 `-race` 下跑真实 TCP 端到端样例又暴露并修复了两处隐蔽竞争：

- **`av.RWBaser` 时间戳竞争**：重连迁移观众时调用 `CalcBaseTimestamp()`，与该观众
  发送协程里的 `RecTimeStamp()` 并发访问 `BaseTimestamp/LastVideoTimestamp/...`。
  修复：`BaseTimeStamp/CalcBaseTimestamp/RecTimeStamp` 全部纳入结构体已有互斥锁。
- **HTTP-FLV 响应写入竞争**：`handleConn` 返回时 net/http 会 flush/回收
  `ResponseWriter`，而 `SendPacket` 协程可能仍在写同一个 `ResponseWriter`
  （`http.ResponseWriter` 不允许并发使用）。修复：新增 `writeMu` 串行化所有
  `ctx.Write`，并增加 `senderDone` 通道，`Wait()` 同时等待「关闭信号」和
  「发送协程彻底退出」后才把控制权交还给 net/http。

### 2.5 同步原语总览

| 共享数据 | 保护方式 |
| --- | --- |
| stream key → Stream 映射 | cmap（分片锁）+ key 级注册互斥（防并发重连丢观众） |
| Stream.r / isStart | `Stream.lock` RWMutex |
| 观众集合 ws | cmap；删除用 `Pop` 实现幂等关闭 |
| PackWriterCloser.init | 独立 `initMu` RWMutex |
| 传输协程生命周期 | `stopOnce` + `done` channel（重连方等待退出） |
| 清理周期 | 每实例 `atomic` 变量，可调，无全局竞争 |
| 观众 packetQueue | 不关闭 + `select` 发送 + `sync.Once` 关停 |
| RWBaser 时间戳字段 | RWBaser 内部互斥锁（重连迁移与发送协程并发） |
| HTTP-FLV ResponseWriter | `writeMu` 串行化 + `senderDone` 等发送协程退出 |

## 3. 验收方式与可观察结果

### 3.1 单元/并发测试（含竞态检测）

```bash
cd src
GOPATH=$(pwd)/.. GO111MODULE=off go test -race -count=1 ./vendor/sheepbao.com/media/protocol/rtmp/
```

覆盖：重连迁移与配置重发、积压裁剪保留配置/关键帧、写端关停幂等无 panic、
超时回收与同名重推、超时观众单独摘除而健康流保留、以及「8 路观众频繁进出 +
6 次发布者替换 + 清理协程同时扫描」的压力测试。`-race` 下全部通过。

### 3.2 真实 TCP 端到端样例

```bash
GOPATH=$(pwd) GO111MODULE=off go build -o /tmp/livedemo ./src/test/livedemo/
/tmp/livedemo

# 带竞态检测运行（推荐，已连续多次 0 race）
go run -race ./src/test/livedemo/
```

该样例在本机回环地址上启动真实的 RTMP 服务与 HTTP-FLV 服务，用 `core.ConnClient`
真实推/拉 RTMP，用 net/http 真实拉 HTTP-FLV；每个媒体包末尾带「代际标记」字节，
用于证明数据来源。三种场景的可观察结果：

- **重连场景**：老 RTMP 观众在新发布者上来后，收到的第一个新代际包是视频
  sequence header，随后收到关键帧，且代际 1 的旧包一个都不会再出现；重连后
  新加入的 RTMP 观众与 HTTP-FLV 观众首包均为 sequence header、其后紧跟关键帧。
- **积压场景**：服务端日志可观察到 `packet queue full, prune backlog` 与
  `backlog pruned: dropped=... kept=...`；被保留的全部是配置/关键帧。慢观众
  在持续积压、多次裁剪后仍不断收到关键帧（不卡屏），健康观众吞吐量不受影响。
- **超时/清理场景**：主动断开的观众写端在一个清理周期内从流中消失（无需等
  超时）；发布者与全部观众都消失后日志出现 `reap empty stream`，map 中该流被
  删除；随后用相同 key 重新推流能够正常建立，并向新观众输出可解码画面。

样例最终输出 `ALL SCENARIOS PASSED`（断言全部通过时退出码为 0）。

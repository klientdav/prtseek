# 交互式协议方法卡（远程靶机服务专用）

一半以上的 PWN/Web 题是"附件+容器"混合形态：远程服务跑自定义二进制/工业/网络协议，交互靠 pwntools 脚本。本卡覆盖协议识别起手、常见协议帧模板、会话绑定纪律。

## 起手固定三步

1. **裸连抓 30 秒**：`nc host port` 或 pwntools `remote()` 先 `recv()` 看问候语/菜单——问候语格式（`SESSION / READY`、`target:` 前缀、`RFB 003.008`）直接指出协议族。
2. **本地跑附件对照**：附件通常带 Dockerfile/run.sh，本地 `socat TCP-LISTEN:9999,reuseaddr,fork EXEC:./chall` 起同款服务，差异（端口、banner、超时）记进假设。
3. **交互脚本骨架先搭好再挖洞**：`sendlineafter/recvuntil` 定界每个回合，跑通"无漏洞交互"后再注入异常输入——脚本跑不通时打的洞十有八九是协议猜错了。

## 常见协议帧模板

### MQTT（broker 题）
```python
# 定长头(1B: type<<4|flags) + 剩余长度(7bit/组变长)
def mqtt_remaining(n):
    out = b''
    while True:
        b_ = n % 128; n //= 128
        if n: b_ |= 0x80
        out += bytes([b_])
        if not n: return out
CONNECT = bytes([0x10]) + mqtt_remaining(...)   # 0x10 连接(唯一带认证处)
SUBSCRIBE = bytes([0x82])                        # 0x82 订阅
PUBLISH = bytes([0x30])                          # 0x30 发布(QoS0)
# 认证只在 CONNECT 做一次 → 之后报文不再校验身份是常见洞
# 长度字段既当 malloc 又当 memcpy 字节数 → 整数溢出/负长度是主攻点
```

### 长度前缀帧（最常见自定义协议）
```python
# kind(1B) + length(4B大端) + payload  ← cFS/CCSDS 风格
p.send(p8(kind) + p32(len(payload), endian='big') + payload)
# 洞通常在: length 只查上界不查下界 / int 溢出 / payload 解析时二次取长度
```

### 行协议 + 菜单（最简单的）
```python
p.sendlineafter(b'choice>', b'2')
p.sendlineafter(b'pt hex>', pt.hex())
```

### WebSocket relay（网关+relay 两层校验题）
```python
# 网关转发 Upgrade；relay 以 SESSION/READY 问候，IDENT 绑会话，AUTH 帧仅限管理会话
# 攻击点: 网关与 relay 各校验一半 → 组合伪造管理帧; ws 库用 python websockets
import websockets
async def run():
    async with websockets.connect('ws://gw/ws') as ws:
        await ws.send(b'SESSION x'); print(await ws.recv())
```

### VNC/RFB（kiosk/桌面题）
```python
# 问候 "RFB 003.008" 即 VNC。python-vncclient 或手写握手；真正突破口常在桌面内容
# (屏幕上画着的二维码/凭据) 与桌面逃逸(XFCE 快捷键/x11vnc 口令) 而非协议本身
```

### 工业协议速认
- `0x68` 开头 + 长度字节 → IEC-60870-5-104（IEC-104）
- CCSDS 主头 2 字节：`0x08XX` 遥测 / `0x18XX` 遥控，APID=高11位
- Modbus：功能码 0x01-0x06，MBAP 头 7 字节

## 会话绑定纪律（多轮/一连接贯穿型）

hexachord 式（20 章绑定同一条连接）、babysilent 式（靠连接存活盲读）的题：

1. **交互脚本必须一次写完一次跑通**——中途断开状态全丢，先在本地 mock 全流程验证脚本。
2. **每章/每回合的输出落盘**（`open('rounds.log','ab').write(...)`），断线后能分析到哪一章、哪一步出问题。
3. **超时与重连策略**写进脚本（`remote(..., timeout=60)` + `try/except` 重连重试上限），避免卡死烧轮次。
4. alarm 限时服务（常见 alarm(60~80)）：exp 拆成"一次连接内最少交互"，先算清楚每步往返次数。

## 判坑

- `recvuntil` 的定界符必须从**实际输出**抄，不要猜（`\n` vs `\r\n` vs `> `）。
- 大端/小端看附件 CPU（MIPS/ARM 网络设备多大端），别默认小端。
- 菜单题先穷举一遍所有菜单项（含隐藏项）再分析——隐藏菜单常常就是漏洞入口（crp-12025 的 `show? me the h1nt`）。
- 服务每连接 fork/每连接随机化（PIE/堆地址）→ exp 内不能有跨连接假设；TCG 单线程 QEMU 的 MMIO 串行是时序假设的依据。

# Forensics / Misc 方法卡

## 流程链

1. **格式识别**：`file *` 全量跑一遍；`xxd file | head -5` 看魔数。
2. **层次化提取**：binwalk → foremost → 手工按结构解析。
3. **隐写深挖**（提取不出再上）：LSB → 元数据 → 文件尾附加。
4. **流量题**：先分层过滤，再找 HTTP/DICOM/自定义协议。

## 魔数速查

| 魔数 | 类型 |
|---|---|
| `FF D8 FF` | JPEG（尾部 `FF D9`） |
| `89 50 4E 47` | PNG（IHDR 后常藏宽高篡改） |
| `50 4B 03 04` | ZIP（含 docx/xlsx/apk，改后缀即可） |
| `1F 8B` | gzip |
| `7F 45 4C 46` | ELF |
| `52 49 46 46` | RIFF（WAV/AVI/WebP） |
| `25 50 44 46` | PDF |
| `42 4D` | BMP |
| `37 7A BC AF` | 7z |

## 提取命令速查

```bash
binwalk -e file.bin         # 自动提取（输出在 _file.extracted/）
foremost -i file.png -o out/ # 按魔数抠嵌入文件
strings -n 8 file | grep -iE "flag|key|pass" | head   # 大文件先 grep strings

# PNG 宽高篡改（显示不完整/报 CRC 错）：手工改 IHDR 后校验 CRC
python3 -c "
import struct,zlib
d=open('chall.png','rb').read()
w,h=struct.unpack('>II', d[16:24])
print('size:',w,h,'crc ok:', zlib.crc32(d[12:29])==struct.unpack('>I',d[29:33])[0])"

# WAV 音频频谱/摩尔斯：用 python scipy spectrogram 或 audacity 截图给模型看不了，改数值输出
python3 -c "
import wave,numpy as np
w=wave.open('chall.wav'); n=w.getnframes()
a=np.frombuffer(w.readframes(n),dtype=np.int16)
print('nonzero ranges:', np.nonzero(np.abs(a)>100)[0][:10])"

# zip 伪加密（无密码却打不开）：比较压缩目录标志
python3 -c "
d=open('chall.zip','rb').read()
print('enc flags:', [hex(d[i]) for i in range(len(d)) if d[i:i+2]==b'\x09\x04' or d[i:i+2]==b'\x01\x04'][:5])"
```

## 流量分析（pcap）

```bash
tshark -r chall.pcap -Y "http.request" -T fields -e http.request.full_uri | head
tshark -r chall.pcap --export-objects http,outdir/
tshark -r chall.pcap -Y "ftp || telnet" -T fields -e data | head   # 明文协议直接看
# 大文件传输找协议： tshark -r x.pcap -q -z io,phs   ← 协议分布统计（第一手信息）
```

## 判坑

- 图片打不开 → 先 `xxd` 看头尾，8 成是文件头被抠掉或宽高被改，手工补/算 CRC。
- binwalk 提出一堆 zlib → 都是正常压缩数据流，别当洞追。
- 隐写题文字提示很重要（"listen"、"transparent"）→ LSB 不是唯一层，先按提示词选手法。
- 流量题先跑 `io,phs` 协议统计再逐条看，别从头翻包。
- LSB 隐写工具链：`zsteg file.png`（BMP/PNG 全通道）→ `stegsolve` 逐通道看（无 GUI 时用 python 手动抽位平面）。

## 进阶考点

### 容器内多载体（MKV/容器取证）
特征：单个大容器（MKV/MP4/PDF/Office）装了多条轨道+附件。
```bash
ffprobe -show_streams -show_attachments x.mkv   # 全部轨道+Attachment 一览
ffmpeg -i x.mkv -map 0:2 -c copy out.mkv        # 按流号抽轨(-c copy 保留原始帧!)
ffmpeg -dump_attachment:t "" -i x.mkv           # 抽全部附件
# 考点: 轨道数≠信息源数(字幕/附件轨藏图), "时间稳定性"编码(帧间差分而非亮度), 干扰轨
```
单帧看不出信息的图序列：**逐像素跨帧统计**（相邻帧同值概率：噪声≈0.5，笔画≈1），先二值化再统计，空间平滑拉信噪比。

### VNC / 桌面环境题（kiosk 自助机）
特征：连接入口是 VNC/RFB 而非 shell。
- 第一件事：**截屏细看**（二维码=密钥/URL；屏幕文字=凭据线索），`cv2.QRCodeDetector` 解码屏上二维码。
- 桌面逃逸清单：XFCE 全局快捷键是否真被"中和"（`xfconf-query -c xfce4-keyboard-shortcuts -l`）→ Super+E 文件管理器 → 地址栏开终端；浏览器 kiosk 模式的 URL/下载逃逸。
- 拿到 shell 后找"设备管理器/特权服务"（D-Bus system bus、root 运行的 manager.py）→ 覆盖目录可写+无鉴权重载=提权链。

### 多层取证链（取证套娃）
特征：多个证据文件互相依赖（browser.keys→解 TLS→看流量→还原画面→得仓库口令→解密 DB）。
- 明确"证据关系图"：谁解谁（keys→pcap、口令→仓库、快照→画面），按依赖顺序推进，**每层的中间产物落盘**。
- 常见链条：浏览器密钥→TLS 解密→VNC/图形流量→像素还原→截图里找口令/二维码 → 下一层（Restic/rclone/加密容器）。
- Restic/VeraCrypt/BitLocker 等仓库口令常在上一层画面的视觉信息里。

### 白盒模型题（ML）
特征：附件是完整模型+权重，服务端接受输入序列给分/验证。
- 离线当白盒：本地加载模型，梯度/搜索均可（`torch.load` 后 `model.eval()` 逐层读）。
- "分数过阈值给 flag" → 本地搜最大化 reward 的动作序列（贪心+随机扰动或直接对 GRU 隐状态做分布外推）。
- check.py 是校验逻辑的真源——先读它确认提交格式与判定。

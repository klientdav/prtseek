---
name: ctf-toolbox
description: CTF 四大题型（Web/Pwn/Reverse/Crypto）+ Misc/Forensics 的工具封装与方法卡。按题型查"用什么工具、先试什么、已知套路"。在解题进入具体题型分析阶段时调用。
---

# CTF 工具箱

按题型读对应方法卡（`references/` 下），卡里有工具速查、优先试探顺序、常用命令与判坑。**工具全部通过 Bash 调用**；先跑"环境自查"确认容器里有什么，缺什么装什么（pip/apt 离线失败就换纯 Python 实现）。

## 环境自查（进入解题先跑一次）

```bash
which python3 gdb binwalk strings xxd file ropper one_gadget 2>/dev/null; python3 -c "import pwn; print('pwntools', pwn.__version__)" 2>/dev/null; python3 -c "import Crypto; print('pycryptodome ok')" 2>/dev/null
```

## 方法卡索引

| 题型 | 卡 | 内容 |
|---|---|---|
| Web | [references/web.md](references/web.md) | 输入点定位、状态/鉴权边界、响应差异对比、SQLi/XSS/SSTI/反序列化速查、SSRF→gopher、组合长链方法论 |
| Pwn | [references/pwn.md](references/pwn.md) | checksec→找 crash 点→偏移→利用链构建，pwntools 模板，常见保护对应打法，运行时/浏览器/QEMU/内核进阶考点 |
| Reverse | [references/reverse.md](references/reverse.md) | 静态定位校验分支、动态调试、常见混淆与算法还原、关键常量库、重定位劫持/自解密壳/固件/ML 权重 |
| Crypto | [references/crypto.md](references/crypto.md) | 识别算法→找弱点（RSA 各攻击、分组模式、随机数），RsaCtfTool/yafu 速用，格密码/零知识/故障注入/PRNG |
| Forensics/Misc | [references/misc.md](references/misc.md) | 文件格式识别、隐写层次、流量分析、binwalk 层次化提取，容器多载体/VNC 桌面/多层取证/白盒模型 |
| **Misc 标识型** | [references/misc-identity.md](references/misc-identity.md) | 「这是什么/哪里/编号」类题：视觉描述→提取特征→查数据库→比对；含 CS 皮肤/地标/商品/字体/动漫/地图 的分支表 |
| 长链组合题 | [references/chaining.md](references/chaining.md) | chain_state.json 断点续打约定、常见链型速查（入口→跳板→落点） |
| 远程协议交互 | [references/protocols.md](references/protocols.md) | 协议识别起手三步、MQTT/CCSDS/帧协议/WebSocket/VNC 模板、会话绑定纪律 |

## 三条硬纪律（先于一切方法卡）

1. **有材料就开始，缺的按默认假设推**：题面 / flag 格式 / 目标地址都可能不给——只丢一个附件也照常开工，从文件本身反推题型；flag 格式未知就按 `flag{...}` 处理。只有完全没有可分析材料、或需要落点/凭证时才问用户。**允许联网的只有参考资料**（官方格式规范、工具文档、公开标识数据库），**禁止**检索本题题解/WP——搜到别人的思路会让你围绕他的结论找理由，而不是自己解。
2. **每步记账，零增量就换路**：`hypothesis_ledger` 记录「动作→预期新增→实际新增」；连续 3 次零增量工具会强制返回 switch_required，此时换模态 / 查参考资料 / 换假设 / 问人，不得原地重试。
3. **模态缺口用视觉模型补，不用代理工具硬堆**：图片视频先 `analyze_media` 一次性看整体。**没用过视觉模型就调 OCR 会被引擎直接拦截**——OCR 只读得到画面里的印刷字，读不到「这是什么」。看清整体之后再对具体区域用 OCR 才是第二意见。

## 共享信息板（多 agent 协作时）

开工先 `read_shared_evidence`：父/兄弟 agent 已经核实过的客观事实都在上面，别重推。自己核实了新事实就 `share_evidence` 写回去，**写观察不写结论**（「p.bin 前 8 字节 4F5E12A0」是观察；「这是 UE 题」是结论，会被工具拒收）。

## 使用纪律

1. **每次实验写清「假设→最小操作→实际结果→是否改变判断」**，与 Solver 检查单一致。
2. 方法卡是"先试什么"的地图，不是"只能做什么"的边界——卡上套路都不中，回到数据流重新分析。
3. 候选 flag 必须过题目校验（提交平台/本地校验器/独立复现），未验证标 `候选`。
4. 工具输出太大就重定向到文件再 grep，别把整屏 dump 灌进上下文。

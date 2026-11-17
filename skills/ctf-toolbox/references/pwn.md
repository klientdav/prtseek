# Pwn 方法卡

## 流程链（每步有产物再进下一步）

1. **checksec** → 确认保护：`checksec ./pwn` 或 `python3 -c "from pwn import *; e=ELF('./pwn'); print(e.checksec())"`
2. **文件识别**：`file ./pwn`（架构/静态动态）；`ldd ./pwn` 看 libc 版本。
3. **找 crash 点**：静态看 `gets/scanf/read/strcpy` 危险函数：`objdump -d ./pwn | grep -E "gets|read|scanf|strcpy|sprintf"` 或直接 `strings ./pwn | grep -E "flag|/bin/sh"`。
4. **偏移**：`cyclic 200` 喂入 → 崩溃后 `cyclic -l <崩溃地址值>` 得偏移。
5. **利用链构建**（按保护选下表打法）。

## 保护 → 打法对照

| 保护 | 现象 | 打法 |
|---|---|---|
| 无 NX，无 canary | shellcode 直接进栈 | ret2shellcode（找可执行段：`readelf -l` 看 RWE 段） |
| NX 开，无 PIE | 栈不可执行，地址固定 | ret2libc：ROPgadget 找 `pop rdi; ret`，先 leak got 再算 libcbase |
| canary 开 | 栈溢出要过金丝雀 | leak canary（格式化字符串 `%11$p` 或逐字节爆破） |
| PIE 开 | 程序地址随机 | leak 程序地址（puts@plt 地址低 12 位不变）推算基址 |
| Full RELRO | GOT 不可写 | 别打 GOT，改打 hook（`__free_hook`/`__malloc_hook`，glibc<2.34）或 exit_handlers |

## pwntools 模板

```python
from pwn import *
context(log_level='debug', arch='amd64')
# p = process('./pwn')  # 本地
p = remote('host', port)

# leak libc
p.sendline(b'%11$p')            # 格式化字符串 leak canary 示例
canary = int(p.recvline(), 16)

# ret2libc 骨架
elf = ELF('./pwn'); libc = ELF('./libc.so.6')
pop_rdi = ROP(elf).find_gadget(['pop rdi', 'ret'])[0]
payload = flat(b'A'*offset, pop_rdi, elf.got['puts'], elf.plt['puts'], elf.symbols['main'])
```

## 工具速查

```bash
ROPgadget --binary ./pwn | grep "pop rdi"     # ROP gadget
one_gadget ./libc.so.6                        # libc 一把梭 gadget
python3 -c "from pwn import *; print(libc.search(b'/bin/sh').__next__())"
```

## 判坑

- 本地能打通远程打不通 → 先对比 libc 版本（`strings libc.so.6 | grep "GNU C Library"`）；环境差异（ASLR 关闭与否）其次。
- `ret2libc` 后 main 重入造成栈不平衡 → 加 `ret` gadget 对齐 16 字节（movaps 问题）。
- 格式化字符串偏移从 `%6$p` 开始试（x86-64 前五个寄存器占位）。
- 静态编译题先搜有没有现成 `system`/`execve` 调用，省掉 leak。

## 进阶考点（现代强网杯 PWN 的主力，占一半以上）

### 语言运行时 / 字节码 VM
特征：附件是 `.abc`（OpenHarmony JS）、OCaml 编译的自研 VM、d8+patch（V8）、Java/Kotlin VM。
打法套路：**运行时对象内存布局 → 找 patch 引入的类型混淆/越界 → cage 内任意读写 → 泄 PIE → 劫持控制流**。
- V8/d8：先看 patch diff（TryMergeLoop/Phi 类型推断类错标最常见），用 `%DebugPrint` 系脚本看对象布局；指针压缩开启时对象是 32 位 cage 内偏移，不是进程地址。
- 自研字节码 VM：逆 opcode 分发表（`objdump -d` 找大 switch），整理值编码（如 `(堆偏移<<4)|tag`），重点看 **GC 的标记/压缩与 opcode 校验的差异**——type 不被扫描、stale 偏移不清理是 GC 类洞的固定模式（babel 题）。
- seccomp 白名单没有 execve →ROP 拼 `open("/flag")+read/write`，注意 fd 编号（close(0) 后 open 返回 0）。

### 浏览器渲染进程（Firefox/Chromium）
- Firefox：从 `libxul` 符号取偏移（vptr-偏移为 PIE 基），渲染进程 stdout 常接回 TCP；目标多为执行 `/readflag`（弱化沙箱题）。
- Chromium 系：V8 heap sandbox 是第一道墙（cage 内读写→再逃逸）。

### QEMU 设备 / 虚拟化
特征：附件是改过的 QEMU（`-M q35 ... 挂 ctf-* 自定义设备`）或 KVM 嵌套虚拟化。
- 自定义设备：逆 `ctf_*_class_init` 找 MMIO/PIO 回调表 → 溢出/UAF 在 `read/write` 回调里；TCG 单线程 = MMIO 回调串行（时序稳定，堆喷好安排）。
- 每连接 xinetd fork → PIE/堆地址每连接随机，exp 不留跨连接假设。
- KVM 嵌套（shadowledger 类）：guest 内先建 VM，再打 KVM 子系统；无符号时从 exp 硬编码常量+运行时泄露反推。

### 内核 / Windows 驱动
- Linux LPE：看 cmdline 关了什么（userns/io_uring/perf/BPF 常被关），攻击面只剩通用 syscall + 自编译内核版本找已知 CVE 或题目自留洞；`/flag` 常挂块设备（`/dev/vda`）需提权后读。
- Windows 驱动：IOCTL 全 `FILE_ANY_ACCESS`+`METHOD_BUFFERED` 时边界全靠驱动自查；找 handler 表（.kdp 段）逆 23 个 handler；SDDL 允许 AU 读写 = User 组可直接 `CreateFileA("\\\\.\\Driver")`。

### 工控 / 物联网协议题
特征：MQTT broker 裁剪版、cFS 卫星测控（HK/HS 表上传）、IEC-104 装置。
- "配置表当可信代码执行"是主模式（拷贝表搬包、动作表发包）：表内容即 payload。
- 能力位继承：`+net_bind_service` 跨 execve 保留 → 降权子进程仍可绑低端口；借另一个进程（oper）读 flag 是多进程题的常规链。
- 认证只在 CONNECT/握手做一次 → 之后报文身份不校验，跨报文堆利用。

### 多线程游戏/服务
C++ 多线程共享堆（6 线程命令处理）→ tcache/堆布局受线程调度影响；`mw show` 打印的 `description_addr/head/key` 是泄漏面，`whisper` 写入点是控制面——先把"看什么、写什么、每次写多少字节"列成表再构造。

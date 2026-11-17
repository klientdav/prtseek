# Reverse 方法卡

## 流程链

1. **识别**：`file ./chall`；加壳检测 `strings ./chall | head -20`（几乎无字符串=壳/混淆）、UPX 特征 `upx -d` 先脱。
2. **入口定位**：找 "correct/wrong/flag" 字符串 → `strings -t x ./chall | grep -iE "correct|flag|wrong|congrat"` → 反编译器跳到引用处。
3. **还原算法**：校验分支通常是「输入变换 → 与常量比较」；把变换逆过来。
4. **动态验证**：算出候选输入后实际跑一遍程序确认。

## 静态分析速查

```bash
# 字符串 + 偏移（先跑这个）
strings -t x ./chall | grep -iE "flag|correct|wrong|success"

# 反编译：有 ghidra/idat 用之；快速看汇编用 objdump
objdump -d -M intel ./chall | grep -B5 -A15 "cmp.*flag" | head -50

# 符号还在的话直接看主逻辑
nm ./chall | grep -iE "check|verify|main|encrypt"

# Python/C#/.NET 程序
file ./chall   # → Python: pip install pycdc uncompyle6;  .NET: ilspycmd;  Java: jadx
```

## 常见变换还原

| 变换 | 逆运算 |
|---|---|
| 单字节 XOR key | 与密文再 XOR；已知明文法：比较 `flag{` 前 5 字节推出 key |
| 逐字节减/加 | 反向加减；密文常量已知时直接算 |
| base64 变表 | 解码时用程序里的表替换标准表 |
| RC4 | 密钥在程序里通常硬编码，找到后标准 RC4 解 |
| AES/DES | 找 key 和 IV（常在 .rodata，`strings` 或 `xxd`）；ECB 无 IV |
| TEA/XTEA 系 | 标准 TEA 解密轮次相反，delta 与轮数从反编译里抄 |
| 自定义 VM | 先抄 opcode dispatch 表，写解释器模拟，再逆向求解 |

## 关键常量库（看到即认出）

- `61 88 0C 47` → TEA delta 0x9E3779B9（字节序相反）
- `0x67452301 0xEFCDAB89...` → MD5 / MD4 初始化
- `6A09E667 BB67AE85...` → SHA256 初始化
- `0xEDB88320` → CRC32 查表多项式
- `9E3779B97F4A7C15` → splitmix64 / xxhash

## 动态调试（静态看不懂时）

```bash
# ltrace/strace 快速看调用了什么
ltrace -i ./chall 2>&1 | head -30; strace ./chall 2>&1 | grep -E "open|read" | head

# gdb 断点在校验比较处（地址从反编译来）
gdb ./chall -ex 'b *0x401234' -ex 'run' -ex 'info registers' -ex 'x/32bx $rdi'
```

## 判坑

- 输入被逐字节校验且**逐字节报错位置不同** → 逐字节爆破（每个字节试 256 个值看程序反馈）。
- 反编译器给出的伪代码可能省略无符号/有符号差 —— 比较大小处注意 `int` vs `unsigned`。
- "输入长度必须为 N" 是解题条件不是障碍：先按长度构造。
- flag 在程序里但加密过：先找 flag 密文常量，再找解密函数输入它，比硬逆向输入变换快。

## 进阶考点（反逆向对抗 / 固件）

### 加载期壳 / 重定向劫持
特征：静态看 main 平淡无奇、校验函数不在符号表、`.rela.plt` 大小异常。
- ELF 重定位劫持套路：`R_X86_64_COPY` 注入假符号 → 覆盖 `.rela.plt` 为隐藏 Rela 表 → ld.so 重定位阶段执行解密 stub（藏在 LOAD 段末页缝隙/segment slack）。
- 对策：`readelf -r -d` 看重定位表 anomalies；gdb `catch load`/断 `_dl_relocate_object`；比较 `ldd` 前后内存段变化。
- 单步异常解密（每条指令 trap 一次逐条解密）：用 gdb 的 `handle SIGSEGV stop nopass` + 脚本化单步，或 unicorn 模拟执行把异常当 hook。

### 环境检测反调试
`ptrace(PTRACE_TRACEME)`、`/proc/self/status` TracerPid、时间差（rdtsc）、`getenv` 检测——**环境检测结果常混入解密密钥流**（不是简单跳转反调试），patch 掉检测会让解密错位。对策：识别检测点的输出流向，给 unicorn/模拟环境喂"正确"的检测结果（如时钟固定值）。

### 固件逆向
特征：`fw_a`（验证器 ELF）+ `fw_b.bin`（被验固件）+ `ota_package.bin`（升级包/藏 flag）。
```bash
binwalk -e fw_b.bin          # 先拆分区/文件系统
strings fw_b.bin | grep -iE "version|sig|verify"   # 找信任链关键字
# "双固件信任链": A 验 B 的签名/哈希 → 找 A 里的校验逻辑, keymat 常从 B 变换导出
# 参数长度检查(32 hex=16B, 16 hex=8B)说明密钥材料切分 → 只有前 N 字节参与本题
```

### 白盒 ML / 权重文件
特征：`.npz`/`.pt`/`.bin` 权重、check.py 校验器、无源码工程。
```python
import numpy as np
a = np.load('model_A.npz')          # 对照正常权重
b = open('model_B.bin','rb').read()
# 等长 .bin 与 .npz → 逐数组 diff(可能重排/置零/加噪), 结构可从 A 推
# torch.load/checkpoint.pt → 直接读 state_dict 看层名
# 考点常见: 权重被置换(找置换矩阵)、被量化(逐层逆量化)、触发条件藏在某层偏置
```

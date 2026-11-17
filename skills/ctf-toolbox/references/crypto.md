# Crypto 方法卡

## 流程链

1. **识别算法**：看密文形态（base64/hex/原始字节）、长度规律、题目提示词（"RSA/e/n" 明指；"看起来随机"多半 AES/流密码）。
2. **收集参数**：n/e/c（RSA）、iv/ct（分组）、已知明密对。
3. **找弱点**（下表按命中率排序）。
4. **解出后校验**：明文应含可读内容或 flag 格式。

## RSA 攻击速查（按命中率高→低）

```bash
# 第一步永远是：装 RsaCtfTool 跑一遍常见弱攻击
python3 /usr/share/RsaCtfTool/rsa.py -n $N -e $E -c $C --attack all 2>/dev/null || python3 RsaCtfTool.py ...

# yafu / msieve 分解 n（n < 2^70 基本秒分解）
echo $N | yafu
```

| 特征 | 弱点 | 攻击 |
|---|---|---|
| e=3 且明文短 | 低指数 | 直接开立方根（明文³ < n 时）；不足则 c+n、c+2n 试 |
| e 很小, n 巨大 | 同上 | Coppersmith（Hastad 广播：多组同 e 不同 n） |
| 两组密文共享素数 | gcd(n1,n2)>1 | `g = gcd(n1,n2)` 秒分解 |
| d 泄露过多低位 | 部分 d | Boneh-Durfee / Coppersmith（脚本见 sage） |
| p、q 相近 | Fermat 分解 | `int(math.isqrt(n))` 附近找 |
| n 是 2 个以上素数 | 多素数 | 照常分解，phi 按个数算 |
| n+e+c 全巨大 | 正常 RSA | 看 Wiener（d 大 e 小）或找其他泄露 |

## 对称密码速查

| 特征 | 判断 |
|---|---|
| 密文与明文逐字节 XOR 后全等 | 单字节 XOR（同 ECB 且块为 1）→ 频率分析/已知明文 |
| ECB 模式相同块密文相同 | 可以切片；含图片→ ECB penguin |
| CBC 第一块错后面全对 | IV 被错改，bit-flip 无关 |
| CBC bit-flip | 改前一块让下一块解密变化：`ct[i-1] ^= target ^ orig` |
| 密文流比明文长 | 可能 RC4/ChaCha/流密码，找 key 复用（两密文 XOR = 两明文 XOR，crib dragging） |
| "随机数可预测" | glibc rand() 同 seed 重放；MT19937 状态恢复（收集 624 个输出） |

## 经典套路

```bash
# base64 多层/变表
python3 -c "import base64;print(base64.b64decode('$CT'))"

# 已知明文推 XOR key
python3 -c "
ct=bytes.fromhex('$CT'); pt=b'flag{'
key=bytes(a^b for a,b in zip(ct,pt)); print(key)
# key 循环则把整段解出
print(bytes(a^key[i%len(key)] for i,a in enumerate(ct)))"

# 维吉尼亚（多表替换）：先 Kasiski 定 keylen，再逐列频率分析
```

## 判坑

- `pow(c, d, n)` 解出来不是可读文本 → padding 问题（PKCS#1 v1.5 前导 00 02），剥掉前缀。
- hex 解码后仍有不可读字节 → 先试 base64 再试 gzip（`file` 看魔数）。
- 题目给的 n 很大打不动 → 90% 概率弱点不在分解，回去读题目描述找暗示（"strong primes"、"e is huge"）。
- pycryptodome 的 `long_to_bytes` 解 RSA 明文是标准工具，别手写 int→bytes。

## 进阶考点

### 格密码（NTRU / 多项式环）
特征：`q` 是小素数（如 12289）、多项式环 `Z_q[x]/(x^N±1)`、高斯采样 sigma、Falcon/NTRU 关键词。
```python
# 第一步永远是: 构造格做 LLL/BKZ 约化
from sage.all import Matrix, ZZ
# NTRU 求私钥: [I | h^T] 格上 LLL, 找短向量 (f,g)
# 塔式扩展欧几里得(NTRU 生成)泄露 → 自相关多项式 D=f·adj(f)+g·adj(g) 可从公钥恢复
# 工具: flatter(比 LLL 快的格约化), sage 的 PolynomialRing(Zmod(q),'x')
```
判据：题目给 h = g·f⁻¹ mod q 且 N、q 已知 → NTRU 格约化；给多个环元素问"哪边采样" → 区分统计检验（范数分布/系数矩）。

### 零知识证明（GQ / Schnorr / zk）
特征：`com / chal / res` 三段交互、`res^e ≡ com·y^chal`。
- 实现 bug 优先于数学：**校验指数与私钥混用**（y=pow(flag,x,n) 当公钥、chal 取模私钥）是常见出题模式——找"验证式两边能否同时构造相等"。
- e=2（Rabin 变体）→ com 必是二次剩余，伪造 com=y^(-c)·1 的对称性攻击。
- 随机数来源要逆向（EC 系 ECGenerator/自研 PRNG）→ 预测下一个 chal 是整题的钥匙。

### 故障注入（Fault Injection）
特征：菜单里有 "encryption oracle" 且标注带故障、同一明文出多组密文。
- AES S 盒故障：一对（正确密文, 故障密文）→ DiffL 用法（4 组故障定最后一轮 key）；目标密文 + 已知高位素因子 → Coppersmith 分解。
- 交互 oracle 通常限次 → 先在本地实现同款故障模型模拟，凑够组数再一次连远程。

### PRNG 预测
- glibc `rand()` 同 seed → 直接重放；`srand(time(0))` → 时间窗口枚举。
- MT19937：收集 624 个连续输出恢复状态（`randcrack` 库）。
- EC-based（椭圆曲线离散 log 当生成器）：小域直接 BSGS；输出截断→先做格/枚举恢复。

### 逆向+密码学混合题
二进制承载 oracle（菜单服务）、附件给 N/hint 是常态：**先逆 oracle 的故障模型与加密轮数**（IDAGhidra 找 AES T-table 或 S 盒常量），数学攻击的输入（故障位置、轮数）全部从反编译确认，不要按标准模型假设。

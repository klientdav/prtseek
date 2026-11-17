# 利用链方法卡（多阶段组合题专用）

强网杯级 Web/混合题的主流形态是 **5-7 步链式利用**：每步的产出是下一步的输入（SSRF→Redis→Session 污染→反序列化→文件写→内网横移）。长链失败重试从第 1 步重来是最贵的浪费——用 checkpoint 约定让链可断点续打。

## chain_state.json 约定

在会话工作目录维护一个 `chain_state.json`，**每完成一步就更新**（Read/Write 工具直接写，不用额外工具）：

```json
{
  "task": "cwp",
  "steps": [
    {"n": 1, "name": "bulk数组错位验证", "status": "done",
     "evidence": "omit 参数落到目标 handler，条数变化",
     "artifacts": ["probe.py", "bulk_probe_output.txt"]},
    {"n": 2, "name": "SQL注入取管理员行", "status": "done",
     "evidence": "UNION SELECT 10 列成功, snapshot 行已伪造",
     "artifacts": ["sqli.py", "admin_row.json"]},
    {"n": 3, "name": "快照hook伪造staff身份", "status": "failed",
     "error": "hook 未触发: snap_stale 未置位",
     "retry_hint": "需先触发一次 review 动作刷新缓存"},
    {"n": 4, "name": "写PHP webshell", "status": "pending", "needs": "有效staff会话"}
  ],
  "session_materials": {
    "cookies": "PHPSESSID=...(存文件, 不贴进上下文)",
    "token_file": "staff_session.txt",
    "known_params": {"route": "articles.list", "omit": "owner_not_in"}
  }
}
```

## 纪律

1. **每步 done/failed 都落盘**。failed 步必须写 `retry_hint`（差什么、试过什么）——下一步换路时直接读它，不重跑已证明失败的路。
2. **中间产物存文件不存上下文**：cookie、token、dump 出的数据写文件，`chain_state.json` 里只记路径。上下文里贴大段 base64/hex 是白烧 token。
3. **断点续打**：任何一步失败，先读 `chain_state.json` 回到最近 done 步，只重做失败步及其下游。新会话接手时先读这个文件就能接上。
4. **步与步的边界=可验证产物**："拿到有效 staff 会话"（有文件佐证）是步，"尝试利用"不是步。
5. **最简验证先行**：进入下一步前，用只读探针确认上一步产物真的可用（如 cwp 的"条数随 omit 变化"探针）——链断在第 5 步往往是第 3 步产物本来就不可用。

## 常见链型速查（入口→落点）

| 入口特征 | 中间跳板 | 落点 |
|---|---|---|
| 源码泄露 + 仅环回 SSRF | gopher:// 打 Redis/内网HTTP | Session 污染→反序列化→RCE |
| 批量/网关接口 | 参数白名单绕过/数组错位 | SQLi / 未授权路由 |
| WebSocket relay / pty | 协议内信息差（两端各校验一半） | 管理帧伪造→命令执行 |
| 文件上传（图片/配置） | 双后缀/签名对象分离 | webshell / 组件装载 RCE |
| 内网管理服务可达 | 会话伪造+命令拼接 | root 读 flag |
| Web 层无洞但带转发接口 | /proxyUrl 类接口转达内网二进制服务 | 二进制协议漏洞（Web→Pwn 接力） |

# Witch Chef

一个极简的CTF Agent。

本项目基于 [RuoJi6/ARTEX](https://github.com/RuoJi6/ARTEX) 二次开发，原始项目来自 [Autumn-27/ARTEX](https://github.com/Autumn-27/ARTEX)。保留 Go 模块路径 `github.com/Autumn-27/artex` 和 AGPL-3.0 许可证。


## 快速启动

侧边栏保留 **Agents 管理、LLM 管理、工具管理、设置、文件工作区、技能库**，点击左上角品牌返回对话。工具管理支持查看和绑定系统工具，以及创建、测试、修改、启停、绑定和删除 shell、command、Python script、HTTP 自定义工具。默认编组固定为 `triage`、`command`、`solver`、`writeup` 四个可编辑角色。

### Windows

源码首次运行需要 Go 1.26.10 或更高版本、Node.js 22 和 npm，。双击 `start.bat`执行


## 许可证

本项目沿用 [GNU AGPL-3.0](LICENSE)，保留上游版权和来源。二次开发构建不通过上游自动更新覆盖本项目程序。

## CTF 与 Agent 分派

输入框支持点击或拖放多个附件；文件进入会话隔离工作目录，Agent 收到可读取的绝对路径。`triage` 盘点材料，`command` 可通过 `delegate_agents` 从不同角度并行运行 2–6 个 `solver`；收敛结果可交给 `writeup` 生成 EXP 与 `WRITEUP.md`。子会话继承父会话实际模型配置，并在独立侧栏显示实时动态与查看链接。

Agent 管理仅展示四个默认 CTF Agent；每个角色可调整提示词、模型、轮次与工具可见性。新会话可从默认角色中选择入口，协作关系由默认角色提示词与分派结果定义。


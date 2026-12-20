# 单次执行保护：manual spike

默认不开启。仅为一张新建、独立的 manual spike 卡批准一次 CardeX
执行器启动；已有卡、目标和默认时限不变。首版只接受已登记的明确 Cursor 渠道及模型，
Linux/macOS 使用专用进程组；Windows 10 及以上使用创建进程时绑定的专用 Job Object。
Windows 无法在启动前建立 Job 约束时拒发，不回退到普通进程启动。请求路线并不证明实际模型身份。
本保护不改变 token 上限、订阅额度或供应商计费。Cursor 内部的模型
请求可能超过一次，不在这层控制范围内。

在专用 home 和临时项目中，可用已经登记的精确渠道与模型建立卡片：

```sh
cardex --home "$ISOLATED_CARDEX_HOME" card add --objective spike-lab --kind spike \
  --title 'Isolated spike' --body 'Emit the expected evidence' \
  --single-shot-duration 15m --channel cursor --model <registered-model> \
  --acceptance 'test -s "$CARDEX_CANDIDATE_DIR/evidence.txt"'
```

示例只演示登记，不批准运行。应确保对应目标是 active/manual，且验收命令是独立的显式检查。
授权绑定唯一 attempt 和实际执行器的单次领取。已授权路线不可用时不换路；准备或启动回执不明时
不给第二次机会，也不续跑。专用监督进程在启动前等待已持久化的授权；宿主断开时自行清理执行器组，
恢复流程不凭历史数字 PGID 发信号。恢复时先检查原回执，不要编辑数据库或通过旧程序重派该卡。
相对路径验收脚本从基线提交的独立副本执行；用 `CARDEX_CANDIDATE_DIR` 只读检查候选产物。
只有真实执行器退出 0、合法结果和实际运行通过的独立验收才会完成该卡。失败材料留在隔离工作树，
不会晋级复核或合入。验收时长单独计算，不是模型执行时限的一部分。

存储从 schema 18 加法迁移到 19。schema 16 仍保留给强推理原型，Open 不会把它写成已应用版本。旧程序无法新开 schema 19 数据库；不得混用新旧运行组件。
升级前按运行手册检查在途卡，隔离验证后才替换现有服务。隔离验证时检查下发的 `hard-duration`、`host_finish`（真实退出码、耗时、停止原因）、
`single_shot_disposed` 和 `acceptance.log`。被外部杀死的宿主若没留下真实退出回执，不算成功。

# valuesEqual 基准测试报告（task-4）

## 测试命令

```
go test ./... -bench=ValuesEqual -benchmem -run=^$
```

## 结果概览（ns/op, B/op）

| 场景       | 类型   | 启用 valuesEqual | ns/op | B/op | 相对禁用差异    |
| ---------- | ------ | ---------------- | ----- | ---- | --------------- |
| 同值高命中 | int    | on               | 55.98 | 16   | -81.2% / -98.7% |
|            | string | on               | 60.11 | 16   | -79.9% / -98.7% |
|            | struct | on               | 132.4 | 16   | -55.3% / -98.7% |
|            | slice  | on               | 102.2 | 16   | -64.5% / -98.7% |
| 同值高命中 | int    | off              | 297.7 | 1256 | baseline        |
|            | string | off              | 299.6 | 1256 | baseline        |
|            | struct | off              | 296.1 | 1256 | baseline        |
|            | slice  | off              | 287.3 | 1256 | baseline        |
| 低命中     | int    | on               | 338.7 | 1256 | +11.2% / 0%     |
|            | string | on               | 362.6 | 1256 | +19.2% / 0%     |
|            | struct | on               | 343.8 | 1256 | +16.6% / 0%     |
|            | slice  | on               | 386.9 | 1256 | +27.1% / 0%     |
| 低命中     | int    | off              | 304.6 | 1256 | baseline        |
|            | string | off              | 302.2 | 1256 | baseline        |
|            | struct | off              | 289.8 | 1256 | baseline        |
|            | slice  | off              | 299.8 | 1256 | baseline        |

> 注：相对差异为 (on - off)/off；B/op 差异对比禁用版本。

## 分析

- 同值高命中：启用 valuesEqual 时会提前返回，ns/op 降低 55%~81%，内存分配从 1256B 降到 16B，收益巨大。
- 低命中：启用 valuesEqual 时需要反射/DeepEqual，开销增加 11%~27%，但内存分配不变（写路径仍复制 map）。
- 类型差异：不可比较类型（slice、含 slice 的 struct）在低命中下额外开销更高，原因是 reflect.DeepEqual。

## 建议

- 默认保留 valuesEqual，但应 **仅在命中率高的场景启用**。
- 针对写入低命中（高 churn）场景提供可配置开关：
  - 命中率估计 < 90% 时可禁用以避免 10%~27% 的开销。
- 代码层面可优化：
  1. 对可比较类型走直接比较，避免反射；
  2. 对不可比较类型可引入哈希/版本号，减少 DeepEqual 调用次数。

## 结论

- 现状：在同值场景收益远大于低命中的损耗，整体建议保留，增加配置/分支优化。
- 阈值：低命中额外开销已超过 10%，需优化或提供关闭选项；同值收益明显，无需移除。

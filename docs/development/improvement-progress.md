# 当前版本实施与验证状态

## 接续入口

### 1.27.0 条件格式显示与兼容性

四种原生 Excel 格式共用条件呈现逻辑，新增色阶、数据条、图标集、统计规则及跨表公式。大范围统计按需在后台执行。见[版本说明](../releases/1.27.0.md)和[专项记录](../../validation/1.27.0/workflow-verification.json)。 [v1.27.0](https://github.com/habacat/ExcelLens/releases/tag/v1.27.0) 已发布。Windows 和 Ubuntu 检查通过，四个公开附件及空缓存离线复建均已核验。[交付记录](https://github.com/habacat/ExcelLens/blob/main/validation/1.27.0/github-release.json)

### 1.26.5 跨表视图恢复与搜索响应

跨表视图失败后可从独立快照恢复布局和选区。搜索进度与大结果分别限制写入并发。前台开表与后台预热共用最先发布的索引。见[版本说明](../releases/1.26.5.md)和[专项记录](../../validation/1.26.5/workflow-verification.json)。[v1.26.5](https://github.com/habacat/ExcelLens/releases/tag/v1.26.5) 已发布。四个附件均已从公开链接下载核对。空缓存离线构建与双平台检查通过。[交付记录](https://github.com/habacat/ExcelLens/blob/main/validation/1.26.5/github-release.json)

### 1.26.4 读取、筛选与审计报告重开

多级排序保留已生效的表头，视图成功读取首屏后才应用布局。最近文件保留报告校验信息，快速搜索约束跨表结果和状态响应大小。见[版本说明](../releases/1.26.4.md)和[专项记录](../../validation/1.26.4/workflow-verification.json)。[v1.26.4](https://github.com/habacat/ExcelLens/releases/tag/v1.26.4) 已发布。四个附件均已从公开链接下载核对。空缓存离线构建与双平台检查通过。[交付记录](https://github.com/habacat/ExcelLens/blob/main/validation/1.26.4/github-release.json)

### 1.26.3 大表读取、搜索与分析

文本预览减少预读，索引支持管道符报表分块解析。高级搜索按源序合并，选区统计和透视保留精确值。滚动时优先读取可见区域，待确认的筛选与当前缓存隔离。见[版本说明](../releases/1.26.3.md)和[专项记录](../../validation/1.26.3/workflow-verification.json)。[v1.26.3](https://github.com/habacat/ExcelLens/releases/tag/v1.26.3) 已发布。四个附件均已从公开链接下载核对。空缓存离线构建与双平台检查通过。[交付记录](https://github.com/habacat/ExcelLens/blob/main/validation/1.26.3/github-release.json)

### 1.26.2 筛选结果一致性与审计报告校验

筛选和排序在首屏数据就绪后统一切换。已借出的缓存持续计费，大型响应分块编码，空间不足时优先回收闲置历史结果。审计报告从经过校验的文件句柄读取。见[版本说明](../releases/1.26.2.md)和[专项记录](../../validation/1.26.2/workflow-verification.json)。[v1.26.2](https://github.com/habacat/ExcelLens/releases/tag/v1.26.2) 已发布。四个附件均已从公开链接下载核对。空缓存离线构建与双平台检查通过。[交付记录](https://github.com/habacat/ExcelLens/blob/main/validation/1.26.2/github-release.json)

### 1.26.1 筛选性能与导出校验

长选项使用稳定标识，字典频次复用覆盖筛选前后的完整列。多标签页共享查询缓存预算，下载时按块核验内容。见[版本说明](../releases/1.26.1.md)和[专项记录](../../validation/1.26.1/workflow-verification.json)。[v1.26.1](https://github.com/habacat/ExcelLens/releases/tag/v1.26.1) 已发布。四个附件均已从公开链接下载核对。空缓存离线构建与双平台检查通过。[交付记录](https://github.com/habacat/ExcelLens/blob/main/validation/1.26.1/github-release.json)

### 1.26.0 整列筛选、工作表工具与导出

新增整列高级筛选，修复高级查询执行和恢复、缺失公式结果导出、同名文件覆盖和下载错误。搜索、筛选、排序与导出经过六语言和窄窗口检查。见[版本说明](../releases/1.26.0.md)和[专项验证](../../validation/1.26.0/workflow-verification.json)。[v1.26.0](https://github.com/habacat/ExcelLens/releases/tag/v1.26.0) 已发布。四个附件均已从公开链接下载核对。源码包离线构建和双平台检查通过。[核验记录](https://github.com/habacat/ExcelLens/blob/main/validation/1.26.0/github-release.json)

### 1.25.7 全仓深度代码审计与边界加固

本轮对全仓后端 Go 包、前端 TypeScript 模块与 Windows 系统托盘执行零信任深度代码审计，完成工作簿与样式解析、SQL Server `UNION ALL` 分页与工作表 SQL 布尔语义、精确聚合 `HAVING`/分片去重预算、OPC ZIP64 与表格/合并格结构编辑、动态数组/日期/文本公式函数、检查点原子恢复、前端异步代次守卫及托盘退出响应等五组根因修复与回归单测，并随源码标签直接附带全仓标准七步与竞态八步门禁收据。标签 `fd88bbe` 已正式发布，Windows 完整包、标签源码包、空缓存离线复建、双平台 CI 与四件公开附件匿名下载均已核验通过。实测范围及边界见[版本说明](../releases/1.25.7.md)。[发行及下载](https://github.com/habacat/ExcelLens/releases/tag/v1.25.7) · [公开交付收据](https://github.com/habacat/ExcelLens/blob/main/validation/1.25.7/github-release.json)

### 1.25.6 审阅项 R25–R27 修复与完整发行门禁

本轮回应 1.25.5 独立审阅（R25–R27），在 SQL 固化写入与解码端补齐结构/类型不变量与内存按页硬件 CRC32C 校验，完善分段下载单批区间优先归并，并随源码标签直接附带全仓标准七步与竞态八步门禁收据。标签 `1418230` 已正式发布，Windows 完整包、标签源码包、空缓存离线复建、双平台 CI 与四件公开附件匿名下载均已核验通过。实测范围及边界见[版本说明](../releases/1.25.6.md)。[发行及下载](https://github.com/habacat/ExcelLens/releases/tag/v1.25.6) · [公开交付收据](https://github.com/habacat/ExcelLens/blob/main/validation/1.25.6/github-release.json)

### 1.25.5 代码审计、性能与发行

本轮修复分段下载、固化 SQL 解码、上传指纹和大型 CSV 错误行号。标签 d92354d 已发布，双包、空缓存复建、双平台 CI 和四件匿名下载均已核验。实测范围及边界见[版本说明](../releases/1.25.5.md)。[发行及下载](https://github.com/habacat/ExcelLens/releases/tag/v1.25.5) · [公开交付收据](https://github.com/habacat/ExcelLens/blob/main/validation/1.25.5/github-release.json)

### 1.25.4 R14–R18 处置、全栈根因优化、职责拆分与发布前对抗审计

本版接续 v1.25.3 审阅结论，完成 R14–R18 全部根因处置、前后端超长单文件职责拆分、文本上传并发指纹与分块并行 CSV 索引、零 `CellData` 密集外部行聚合、XLSX 非 ASCII 快速拒绝与 SWAR 扫描等全栈优化，以及发布前五路零信任对抗审计修复。标签 `7ab0f7b` 已正式发布；Windows 完整包（137 项）、标签完整源码包（4,037 项）、空缓存离线源码复建逐字节比对、双平台 CI（`#47118914503`、`#47118915287`）及四件公开附件匿名下载均已核验通过。[GitHub 发行页](https://github.com/habacat/ExcelLens/releases/tag/v1.25.4) · [交付核验收据](https://github.com/habacat/ExcelLens/blob/main/validation/1.25.4/github-release.json) · [版本说明与实测](../releases/1.25.4.md)

### 1.25.3 固化结果完整性、工作簿速度与正式发行

v1.25.2 候选标签通过全仓和双平台 CI，但正式发行基准漏记首次请求已经就绪的索引响应，因此未分发安装包。1.25.3 修复计时并核对实际行数，保留 SQL 分页、工作区摘要、可恢复导出与原生下载。版本说明附同机配对原始样本、独立 SQL 差分、实连与浏览器验证。标签 d075f64 已正式发布。Windows 包、源码包、空缓存离线复建、双平台 CI 和四件公开附件均核验通过。[GitHub 发行页](https://github.com/habacat/ExcelLens/releases/tag/v1.25.3) · [交付核验收据](https://github.com/habacat/ExcelLens/blob/main/validation/1.25.3/github-release.json) [版本验证](../releases/1.25.3.md)

### 1.25.2 固化分页、工作区完整性与端到端性能

R09–R13 的 PostgreSQL 宽行固化、工作区摘要、异常退出暂存回收、Chromium 原生下载与 SQL 独立差分已验证。CSV 和原生 XLSX 在相同输入上完成交替成对测试。标准与 Windows 竞态门禁已通过，正式交付进入标签构建与附件核验。[版本说明与实测](../releases/1.25.2.md)

### 1.25.1 查询审计与结果保真

已完成 R01–R08、查询标签修订绑定和 LIKE 原文百分号修复。同机七对 SQL 微基准、五对十万行 HTTP、二十万行导出读回、在线数据库实连与 Chromium 资源验证见[版本说明](../releases/1.25.1.md)。标准检查七步、Windows 全仓竞态八步、700 项前端测试与静态分析通过。正式标签 v1.25.1 已公开发布。129 项 Windows 包核验、3,962 个源码文件、四件附件匿名下载及空缓存离线复建全部通过。[交付收据](../../validation/1.25.1/github-release.json)

### 1.25.0 跨表 SQL 工作台、全局优化与浏览器资源控制

1.25.0 已于 2026-12-03 正式公开发布，标签 `v1.25.0` 指向 `5616704`。Windows 完整包 126 项（`ExcelLens.exe` 经 UPX 5.3.1 `--best --lzma` 压至 12,651,520 字节）、标签完整源码包 3,945 项、正式性能报告与 SHA-256 清单共四件公开附件均已通过匿名下载逐字节摘要核对；从完整源码包在空缓存、离线 vendor 条件下独立复建的 UPX 压缩 EXE 与交付文件逐字节一致（SHA-256 `279659fff781c33e52a137b54fd5369b1ab25ea66827f5909adc552369bd5757`）。正式浏览器基准 60 秒连续滚动平均 117.6 FPS（P95 14.1 ms，空帧 0 个），包含 64 标签页、100 轮工作簿回收、500 万行 50,000 条逐坐标搜索与百万行条件格式快速滚动核对。公开主线与标签的 Windows / Ubuntu CI（含 `-race`）全部通过。[交付收据](../../validation/1.25.0/github-release.json) · [发行页](https://github.com/habacat/ExcelLens/releases/tag/v1.25.0) · [包核验](../../validation/1.25.0/release-package.json) · [性能矩阵](../../validation/1.25.0/performance-baseline.json)

- **SQL 语义、跨表引擎与全局关系代数优化**：补齐跨表 `INNER`/`LEFT`/`RIGHT JOIN`、`UNION ALL`、`DISTINCT`、`COUNT(DISTINCT)`、最多 8 维 `GROUP BY`、`HAVING`、`IN`/`BETWEEN`/`LIKE` 与 SQL 注释，完善 `NULL`/空字符串/重复表头/前导零/缺缓存公式/编辑修订边界；支持查询结果直接转入分析工作区、生成图表与零分配导出 XLSX；落地跨连接谓词下推、外连接转内连接化简、`INNER JOIN` 自适应构建侧选择、XLSX 快速数值驻留及 5 种在线数据库方言（MySQL/MariaDB、PostgreSQL、Oracle、SQL Server、ClickHouse）参数化编译与跨 schema 标识对齐。
- **Navicat 风格 SQL 工作台、入口折叠与缓存数据库空值展示**：以全屏三栏工作台取代旧窄弹窗（多查询标签页、对象/视图/历史浏览器、语法高亮、别名感知补全、语法错误行列定位跳转、前端精确列头排序与可视化执行计划）；SQL 入口补齐几何居中图标并在经典布局默认折叠至“查找功能”；缓存数据库 `NULL` 在浅/深色全部主题下以浅灰色斜体呈现。
- **浏览器资源控制、虚拟滚动修复与 25 场景同机性能矩阵**：15 万行大表后台 11 秒瓦片缓存回落至 0，18 卡仪表板切页/后台/关闭画布归 0 且缩放 0 次额外查询；修复百万行虚拟滚动缩放下分片渲染时 `scrollTop` 提前推进导致新行与复用行纵坐标偏移的竞态问题；在全部 18 份输入 SHA-256 零变动条件下完成 25 场景与 Microsoft Excel、WPS 表格同机对照与 500 万行索引 SQL 实测。[逐项核对](../../validation/1.25.0/workflow-verification.json) · [版本说明](../releases/1.25.0.md)
- **工程门禁**：全仓标准七步（含 699 项前端测试、174 个 TS 模块 0 环 0 违规、6 语言 5,328 条消息）、Windows 全仓竞态八步与 14 项 Go 静态分析（0 诊断）全部通过。[标准门禁](../../validation/1.25.0/check.json)

### 1.24.1 最新版矩阵与正式交付

1.24.1 已正式发布。Windows、源码和性能附件及 SHA-256 清单均已从 GitHub 下载核对。标签源码的离线重建与交付的压缩 EXE 摘要相同。正式浏览器基准包含 64 个标签页、100 轮工作簿回收和 50,000 条逐坐标搜索核对。连续滚动平均 56.7 帧/秒，P95 帧间隔 18.1 ms，空帧 0 个。Windows 在 4 项测量后报告临时浏览器目录占用，清理状态列在性能附件中。 [交付收据](../../validation/1.24.1/github-release.json) · [发行页](https://github.com/habacat/ExcelLens/releases/tag/v1.24.1)

- 重跑 25 个场景，核对 18 份源文件摘要及 15 个冷暖打开场景的行数、表数和抽样值。首页只列当前 ExcelLens 的结果，保留与 Excel、WPS 的同机比较。常用操作速览和展开表格中的 26 个领先数值已通过 GitHub Markdown 渲染核对。[逐项核对](../../validation/1.24.1/workflow-verification.json)
- 修复了快速重开 SQL 窗口时旧的关闭事件清空新结果的问题。独立复现及连续六次浏览器回归通过。在线只读查询、数据库快照、精确金额及编辑修订读回均通过。
- 全仓标准七步、Windows 竞态八步和 14 项 Go 静态分析通过。发行前后逐文件核对 Git 标签与交付件。

### 1.24.0 工作表 SQL 和浏览器性能

工作表查询、编辑副本命令和在线数据库只读浏览已接入应用。完整性能对比、专项回归、全仓标准及竞态检查的结果汇总在[本版验证](../../validation/1.24.0/workflow-verification.json)。

### 1.23.1 性能审计与发行

已复测 25 个 ExcelLens 场景和 18 份源文件摘要。结合五组 CPU／分配剖面审阅 XLSX 标签扫描与解压、CSV 搜索与冷筛选、分片透视和编辑保存，六组同机交替服务测量中百万行 XLSX 从进程启动至就绪由 554.38 ms 降至 372.71 ms。4 份实表共 86 张表的行偏移与抽样数据完成独立缓存对照。[性能审计收据](../../validation/1.23.1/workflow-verification.json) · [版本说明](../releases/1.23.1.md)

Windows 全仓竞态 8 步、公开树独立标准检查、667 项前端测试及 14 项 Go 静态分析通过。第三组 A/B 已核对原优化工作树与最终源码。1.23.1 已公开发行，标签 `v1.23.1` 指向 `5204812`。Windows 包 124 项、标签源码包 3,889 项、正式性能矩阵及四件公开附件的匿名下载摘要均通过。空缓存、离线 vendor 复建的 UPX 压缩 EXE 与交付文件逐字节相同。公开源码主线与标签 Windows／Linux CI 通过。[发行页](https://github.com/habacat/ExcelLens/releases/tag/v1.23.1) · [构建、下载与复建收据](../../validation/1.23.1/github-release.json) 项目首页已补入 25 个场景的完整性能比较表，涵盖 ExcelLens 1.23.1、优化前基线和同机 Office/WPS 记录。

### 1.23.0 散点趋势线裁剪与数据分析升级

1.23.0 已于 2026-12-02 公开发布，标签 `v1.23.0` 指向 `b8e14fd`。Windows 包的 122 项、源码包的 3,852 项、独立离线复建（UPX 压缩 EXE `12,056,064 B`，SHA-256 逐字节一致）与四件公开附件的匿名下载摘要均通过核验。主线与标签的四个 Windows/Ubuntu 作业全部通过。[发行页](https://github.com/habacat/ExcelLens/releases/tag/v1.23.0) · [发布核验](../../validation/1.23.0/github-release.json) · [性能矩阵](../../validation/1.23.0/performance-baseline.json) · [版本说明](../releases/1.23.0.md) · [专项收据](../../validation/1.23.0/workflow-verification.json)

- `scatterTrend()` 改用单位绘图矩形 Liang-Barsky 直线求交裁剪，修复端点独立截断纵坐标引起的斜率偏差。
- 分析图表由 15 种扩展至 17 种（新增帕累托 ABC 80/20 图与矩形树图，内置模板增至 38 项），支持 TopN 精确累加器合并「其他」、组内排名（工作区 v8 / 分析方案 v6）与透视表零重查阈值预警高亮，六语言目录同步扩充至 5,200 条。
- 从大型前端模块解耦出 `viewport-fallback.ts`、`workspace-profile.ts`、`pivot-query.ts` 与 `chart-paint-advanced.ts`（168 个生产 TS 模块，零环零违规）。保留既有 256 MB 查询预算机制，补充高基数与三份实表的独立进程 Windows 峰值工作集压测（31.2 MB–106.4 MB，源摘要不变）。
- 标准 7 步、全仓竞态 8 步与 650 项前端测试通过，17 种图表共 40 个导出包独立读回，自适应布局缩放 0 查询重绘，三类真实只读样本 5 项回归与两个无 CGO 交叉编译通过。`golangci-lint 2.15.0` 固定四项 Go 静态分析诊断由 125 条清零至 0 条（去除废弃 `reflect.SliceHeader`/`runtime.GOROOT`、修复 `SA2001` 空临界区与 `mirror`/`unconvert`/`copyloopvar`，扩展 14 项检查全部 0 诊断）。桌面人工及原生 Office/WPS 实机对照未执行。[标准门禁](../../validation/1.23.0/check.json) · [竞态门禁](../../validation/1.23.0/check-race.json)

### 1.22.1 分析计算与图表

1.22.1 已于 2026-12-02 公开发布，标签 `v1.22.1` 指向 `d5d5db9`。Windows 包的 122 项、源码包的 3,834 项、独立离线复建与四件附件的匿名下载摘要均通过核验。主线与标签的四个 Windows/Ubuntu 作业通过。[发行页](https://github.com/habacat/ExcelLens/releases/tag/v1.22.1) · [发布核验](../../validation/1.22.1/github-release.json) · [性能矩阵](../../validation/1.22.1/performance-baseline.json)

- 数值计算采用有界精确中间值。601 位计算结果经过筛选、汇总、快照及 CSV/XLSX 导出后均保留，900 个互素分母的求和与独立整数通分一致。
- 图表投影、布局、绘制和命中检测分离。15 种图表共 36 个导出包通过独立读回，窗口尺寸变化触发 0 次查询。
- 标准 7 步、全仓竞态 8 步和 646 项前端测试通过。全仓静态分析 139 → 125 条，新增 0 条。三类真实只读样本的 5 项回归和两个无 CGO 交叉构建通过。桌面人工及原生 Office/WPS 实机对照未执行。[版本说明](../releases/1.22.1.md) · [专项收据](../../validation/1.22.1/workflow-verification.json)

### 1.22.0 分析工作区

1.22.0 于 2026-12-02 公开发布，标签 v1.22.0 指向 2d12ba3。高级报表使用工作区 v7，分析方案 v5 保留指标、筛选及字段重绑。三类真实只读样本、15 种图表导出及自适应布局专项均通过。Windows 7 步标准门禁、8 步竞态门禁、641 项前端测试和双平台交叉编译已通过。Go 静态分析相对上一公开版本新增诊断为零，全部固定依赖与重新生成的 vendor 一致。[版本说明](../releases/1.22.0.md) · [核验范围](../../validation/1.22.0/workflow-verification.json)

| 阶段 | 当前结果 |
| --- | --- |
| 计算及报表 | Go/HTTP 行为回归通过，覆盖旧缓存重开、稀疏指标和跨表方案 |
| 图表及仪表板 | 图像数据包独立读回，容器尺寸变化复用结果 |
| 发行 | Windows 与源码双包完成，四件公开附件匿名下载核对一致 |

交付源码在空缓存中离线复建，EXE 与发布件逐字节一致。主线及标签四个云端检查作业均通过。桌面人工操作与原生 Office/WPS 实机对照尚待进行。 [发行页](https://github.com/habacat/ExcelLens/releases/tag/v1.22.0) · [发行核验](../../validation/1.22.0/github-release.json)

### 1.21.1 历史记录


1.21.1 已于 2026-11-28 公开发布，源码标签 `v1.21.1` 指向 `eec4a56`。本版完成全部 5,053 条六语言消息目录的逐条审校与跨模块术语统一（修正 4,679 条消息、17,418 处译文，统一 714 处重复词条），升级 10 条可变数量消息至完整 CLDR 复数（共 36 条），并落地前后端本地化代码优化（Go 单遍线性模板插值与全整型复数、前端修复硬编码 `zh-CN`/`KiB`/格式器缓存、29 个模块改用语种自适应标点拼接，以及更严格的消息目录门禁）。回归覆盖 11 次无头浏览器语言检查、9 条高级搜索示例、定向竞态、630 项前端单元测试及正式发行性能矩阵。Windows 完整包 122 项（`ExcelLens.exe` 经 UPX 5.3.1 压缩至 11,947,520 字节），标签源码包 3,788 个 Git 文件，四件公开附件摘要与本地交付逐一匹配。桌面人工验收、Office/WPS 实机对照及专业母语人士审校待执行。[发行页](https://github.com/habacat/ExcelLens/releases/tag/v1.21.1) · [版本说明](../releases/1.21.1.md) · [标准门禁](../../validation/1.21.1/check.json) · [工作流验证](../../validation/1.21.1/workflow-verification.json) · [发布矩阵](../../validation/1.21.1/performance-baseline.json) · [包核验](../../validation/1.21.1/release-package.json) · [界面语言与消息目录](localization.md)

## 1.21.0 历史记录

1.21.0 已于 2026-11-28 公开发布，源码标签指向 `2cae14a`。本版更新六种界面语言、托盘语言设置和粗边框交点。回归覆盖 11 次语言检查、9 条高级搜索示例、44 个交点、24 组共边及 6 组分页预览。桌面人工验收、Office/WPS 实机对照及逐条母语审校未执行。[发行页](https://github.com/habacat/ExcelLens/releases/tag/v1.21.0) · [版本说明](../releases/1.21.0.md) · [工作流验证](../../validation/1.21.0/workflow-verification.json)

标签标准门禁及主线和标签的 Windows、Ubuntu CI 均通过，Ubuntu 的全仓竞态通过。加入发行收据后的本机标准检查同样通过。Windows 包 122 项，标签源码包 3778 个 Git 文件。从源码 ZIP 在空 Go 缓存、禁用依赖网络、无 node_modules 条件下重建，UPX 压缩后与发布 EXE 逐字节一致。四件公开附件均经匿名下载，完整文件的字节数及 SHA-256 与 GitHub 记录和本地交付一致。两个 ZIP 使用 HTTP 分段下载并重组。[发布矩阵](../../validation/1.21.0/performance-baseline.json) · [离线复建](../../validation/1.21.0/local-release.json) · [公开下载核验](../../validation/1.21.0/github-release.json)

100 万行 CSV 四对 25 秒同机滚动复核，中位数 34.39 → 34.36 FPS，空白帧均为 0。可见数据未覆盖帧合计 49 → 94，其中新版本第一轮占 79 帧。正式矩阵的单次滚动读数为 28.37 FPS，空白帧为 0。后续按新的实表反馈或滚动覆盖采样接续。[滚动配对](../../validation/1.21.0/scroll-followup.json)

## 1.20.3 历史记录

1.20.3 已公开发布。百万行 CSV 的上传、索引、搜索、两次筛选及六指标汇总通过四对同机验证，耗时中位数 14.15 → 8.66 秒，峰值工作集 222.46 → 236.45 MB。五百万条明细的十阶段回归以及两份真实大型来源的全部行偏移、共享公式锚点和抽样原值核对通过。[版本说明](../releases/1.20.3.md) · [大型样本收据](../../validation/1.20.3/workflow-verification.json)

源码标签 `v1.20.3` 指向 `0993393`。正式矩阵覆盖最高 1000 万行 CSV、100 万行 XLSX、百万行筛选排序、六类条件统计与读取场景，以及 100 轮会话回收。121 项 Windows 包和 3741 个 Git 文件的源码包通过逐文件核对。空缓存、离线、无 CGO 的独立源码复建与 UPX 压缩复现了同一 EXE。四件公开附件已逐一匿名下载并验证 SHA-256。发布源码和标签的 Windows、Ubuntu CI 均通过。[发行基线](../../validation/1.20.3/performance-baseline.json) · [离线复建](../../validation/1.20.3/local-release.json) · [公开交付收据](../../validation/1.20.3/github-release.json)

百万行普通滚动的四对 25 秒复核中，两版中位数 38.88 → 38.74 FPS，空白帧均为 0，可见数据未覆盖帧合计 12 → 27。正式矩阵中 12 段有条件着色就绪读数的轨迹包括 11 段全程就绪及 1 段 93.75%。后续由新的实际样本或热点采样接续。[同一输入的滚动配对](../../validation/1.20.3/scroll-followup.json)


## 1.20.2 历史记录

1.20.2 统一了字体选择器、全部单选下拉菜单、文件选择、进度条与对话框折叠控件的浅／深色护眼主题样式，新增超链接访问后的变色反馈（支持跨表跳转、冻结窗格与工作簿切换重置），补充字体预览、激活高亮与状态栏一键重置 100% 缩放，并移除计算器“计算口径”与多余的常识性提示，统一界面术语与 `MB/GB` 容量单位。619 个前端回归、6 项真实服务与无头 Chromium 专项、完整发行性能矩阵及 GitHub 双平台 CI（含 Linux 全仓竞态）均通过。标签 `9d7706f` 的 Windows 包有 101 项（UPX 5.3.1 压缩后 `ExcelLens.exe` 为 10,046,464 字节），源码包包含 3,699 个 Git 文件，从交付源码断网复建并用 UPX 5.3.1 压缩后 EXE 的 SHA-256 与发行件逐字节一致，四件公开附件匿名下载核对一致。[版本说明](../releases/1.20.2.md) · [交互核验](../../validation/1.20.2/workflow-verification.json) · [离线复建](../../validation/1.20.2/local-release.json) · [完整基线](../../validation/1.20.2/performance-baseline.json) · [公开收据](../../validation/1.20.2/github-release.json)

1.20.1 已完成模块拆分、接口运行时校验和行为回归。24 个真实服务与浏览器专项及图表往返核验通过，617 个前端回归、Windows 全仓竞态和 GitHub 双平台检查通过。标签 `91019cf` 的 Windows 包有 101 项，源码包包含 3691 个 Git 文件。从交付源码在断网依赖模式下复建并用 UPX 压缩，EXE 的 SHA-256 与发行件一致。[版本说明](../releases/1.20.1.md) · [交互核验](../../validation/1.20.1/workflow-verification.json) · [离线复建](../../validation/1.20.1/local-release.json)

同机对 1.20.0 和 1.20.1 共交替打开 24 次。百万行 CSV、千万行 CSV 和百万行 XLSX 首格时间中位数分别从 1064、7720、760 毫秒变为 831、6627、745 毫秒。百万行 CSV 的四轮滚动中位数从 42.05 变为 44.16 FPS；两版空白帧均为零，未就绪数据覆盖帧合计从 18 变为 31。正式矩阵的百万行条件着色 6 条可量测轨迹中有 3 条未全程就绪。[交叉对照](../../validation/1.20.1/paired-reading.json) · [完整基线](../../validation/1.20.1/performance-baseline.json)

1.20.0 已完成严格 TypeScript 迁移、格式与异步状态修复，22 项浏览器专项、613 个前端测试及 Windows 全仓竞态通过。用户随后确认该候选的人工验收通过。[版本说明](../releases/1.20.0.md)

干净候选 `660fbb2` 已完成全部综合测量。百万行、1 万／50 万个键的统计准备中位数分别为 4.38 秒、13.35 秒，每组 48 个暖视口的中位数分别为 2.99 毫秒、2.20 毫秒。百万行样本在 5.24 秒可操作，10.76 秒完成条件着色。报告包含新增六组读取的各轮时间与分配。 [本版综合基线](../../validation/1.19.1/performance-baseline.json) Windows 竞态及候选标准检查通过。

1.19.1 将条件统计的列绑定、分组累计和缺值处理收口到独立聚合器，工作簿适配器负责读取源行。常见低基数键集在有界内存中累计，超出预算继续沿用磁盘索引。视口直接使用解码后的行，展示专用格与源数据分开。20 万行冷建和密集／稀疏视口的新旧程序交替实测，以及 v1 统计缓存双向互读均通过。[版本结果](../releases/1.19.1.md) · [专项收据](../../validation/1.19.1/workflow-verification.json)

宽表无规则列的显示预算与单次预读已修复。完整基准增加两类条件视口和四类源行读序，保留高基数百万行、筛选排序、滚动坐标与像素以及富文本分配。[新旧版本四轮对照](../../validation/1.19.1/viewport-performance.json)

## 1.19.0 历史记录

1.19.0 将条件统计独立为可取消的后台任务。行索引就绪后即可使用工作表，规则通过视口缓存、滑动窗口或磁盘索引求值。缓存发布、大小限制、取消顺序和表尾相对引用均有专项回归。条件计算、行索引、样式与任务生命周期独立成包，工作表适配器按源坐标和源类型绑定。[本版说明](../releases/1.19.0.md) · [专项核验](../../validation/1.19.0/workflow-verification.json)

正式性能流程同时覆盖通用工作负载、百万行低／高基数条件统计、实际坐标与颜色采样以及逐格求值的内存分配。[基线方法](reading-benchmarks.md)

新基线已在干净的公开候选上完整测量。1 万／50 万键的统计准备中位数为 18.73／21.47 秒，48 个暖视口中位数为 3.98／4.01 毫秒。[完整测量](../../validation/1.19.0/performance-baseline.json)

## 1.18.1 历史记录

1.18.1 修复条件格式中本表与跨表固定名称的读取。原件以只读方式在 Excel 和隔离服务核对，目标单元格的日期与着色一致。源码包含两种日期系统的 XLSX 和 XLSB 合成样本，272 格次的原生着色对照通过。

百万行两种键分布均完成整列计数、分组求和、精确匹配和滚动求和，重开复用磁盘索引。千行同源对照中，两版各命中全部 2,040 格，16 个暖视口中位数为 108.40 和 1.99 毫秒。条件表达式编译和统计存储已有独立包，两套引擎共享日期、舍入与通配符算法。桌面人工与 WPS 实机验收待执行。[本版说明](../releases/1.18.1.md) · [专项收据](../../validation/1.18.1/workflow-verification.json)

## 1.18.0 历史记录

1.18.0 已审阅条件格式求值、选区高亮、前后端模块拆分与服务请求。修复已保存报表打开、BIFF8 列显隐、Excel 日期和通配符边界，并校正普通 XLSB 条件公式的读取。源文件按只读方式处理。

Excel 的九格实际高亮与两种格式的冷读和重开结果一致。无头 Chromium 验证报表重新打开、冻结、复制、带格式导出及多格选区。全仓标准检查及 583 项前端回归通过。桌面人工与 WPS 实机验收待执行。[本版说明](../releases/1.18.0.md) · [专项记录](../../validation/1.18.0/workflow-verification.json) · [模块拆分记录](monolith-and-modularization-audit.md)

## 1.17.2 历史记录

1.17.2 增加数据库快照筛选、容量提醒、删除前的引用核对和逐表证据导出。中断采集按文件锁和标记恢复，网格按文件修订复核内容。首页右上角的数据工具支持键盘激活和原生文字复制。

五项 Go 专项和隔离 Chromium 测试覆盖了强制终止采集、等长改写、引用保护、下载摘要与窄屏交互。[本版说明](../releases/1.17.2.md) · [专项核验](../../validation/1.17.2/workflow-verification.json)

## 1.17.1 历史记录

1.17.1 将数据库快照按采集来源留存，支持独立核验、加密备份与离线重开。清理查询缓存会保留快照。源代码附带两个日期系统的 Excel 同源样本和固定摘要。

[本版说明](../releases/1.17.1.md) · [专项核验](../../validation/1.17.1/workflow-verification.json) · [XLSB 兼容性](xlsb-compatibility.md)

## 1.17.0 历史记录

1.17.0 支持 XLSB 原生只读、RAR4／RAR5、主流在线数据库的本机表格快照，并更新解压与 Go 基础依赖。XLSB 与 RAR 共用原工作簿模型和磁盘索引。固定协议由数据库类型确定，Oracle 和 ClickHouse 保留连接方式选择。

[本版说明](../releases/1.17.0.md) · [工作流核验](../../validation/1.17.0/workflow-verification.json) · [XLSB 性能](../../validation/1.17.0/xlsb-performance.json)

## 1.16.1 历史记录

1.16.1 优先提交可见区域的真实单元格，读取进度位于状态栏。性能验收包含同机同文件三轮对照及运动中的单元格点击。[本版说明](../releases/1.16.1.md) · [工作流收据](../../validation/1.16.1/workflow-verification.json) · [滚动对照](../../validation/1.16.1/scroll-render-comparison.json)

## 1.16.0 历史记录

1.16.0 已完成传输历史修复、跨页结果保护、启动异步恢复、全量搜索和发行基准。当前验证包含无头浏览器、Windows 标准和竞态检查，以及有界规模实测。[版本说明](../releases/1.16.0.md) · [工作流收据](../../validation/1.16.0/workflow-verification.json) · [性能基准](../../validation/1.16.0/performance-baseline.json)

## 1.15.0 历史记录

1.15.0 提供受限恢复页、后台任务管理、按物理卷核验的传输预算，以及未完成备份的识别与清理。已审阅并修正前端通知、缓存、图标、切换工作簿和打开文件的时序。维护与验证范围见[本版说明](../releases/1.15.0.md)和[工作流收据](../../validation/1.15.0/workflow-verification.json)。

## 1.14.0 历史记录

1.14.0 提供可选加密的异步备份和可重放迁入事务。编辑与任务记录保留原路径，并通过内容核验绑定目标电脑的新位置。已提交的搜索、筛选、分析、对账与导出允许在关页后完成并接回。当前验证边界和结果见[本版说明](../releases/1.14.0.md)及[工作流收据](../../validation/1.14.0/workflow-verification.json)。

## 1.13.4 历史记录

1.13.4 增加浏览器会话租约与定期回收，本地数据管理可保护旧布局、核验备份和迁入工作成果。隔离浏览器已通过刷新接管、关页回收、备份及迁入。独立计算面板对照覆盖 Excel 原生的 278 个参考结果，包含 243 个函数名和两种日期系统。桌面人工验收及原生 WPS 对照仍待单独验证。[本版说明](../releases/1.13.4.md) · [工作流核验](../../validation/1.13.4/workflow-verification.json)

## 1.13.3 历史记录

本次 v1.13.3 同版修订让行列高亮按点击位置贯穿合并单元格。已复现旧版的整块着色和漏色，并通过 23 组合成工作表、4 组实际费用表的像素对照，覆盖阅读、编辑、缩放和冻结窗格。Windows 工程六步及 560 项前端回归通过。桌面人工验收未执行。[本版说明](../releases/1.13.3.md) · [工作流核验](../../validation/1.13.3/workflow-verification.json)

1.13.3 同版更新将选框调整为固定 2 CSS 像素宽，7 CSS 像素见方的填充柄居中在右、下框线的交点。实际明细账、费用报表和合成表共 56 组像素检查通过，并已验证拖动填充及撤销。Windows 工程六步及 559 项前端回归通过。[本版说明](../releases/1.13.3.md) · [工作流核验](../../validation/1.13.3/workflow-verification.json)

## 1.13.2 历史记录

1.13.2 默认使用经典单行工具栏，可在顶部或 Windows 托盘右键切换选项卡布局。托盘提供程序目录和全部工作簿缓存清理，清理后页面返回首页。已验证 Windows 长短路径混用时的原件保护。[本版说明](../releases/1.13.2.md) · [工作流核验](../../validation/1.13.2/workflow-verification.json)

## 1.13.1 源码候选

本候选因 Windows 短路径原件保护回归撤回，正式发行使用 1.13.2。

1.13.1 默认使用经典单行工具栏，选项卡布局可从顶部右键或 Windows 托盘切换。托盘新增打开程序目录和清除所有工作簿缓存，完整清理后各页面返回首页。[本版说明](../releases/1.13.1.md) · [工作流核验](../../validation/1.13.1/workflow-verification.json)

## 1.13.0 历史记录

1.13.0 将阅读命令整理到五个选项卡，支持按词搜索、折叠和窄窗操作。验证覆盖字体选择、菜单键盘焦点、切簿后的删除确认、编辑副本及短日期呈现。[版本说明](../releases/1.13.0.md) · [工作流核验](../../validation/1.13.0/workflow-verification.json)

桌面人工验收和原生 Excel、WPS 对照留待后续。正式 Windows 包和源码包从同一发行标签生成。[构建方法](../../CONTRIBUTING.md)

## 1.12.2 历史记录

1.12.2 将工作簿版本比较、可重跑的核查包、分级复制、分页底稿、传统批注交换、ODS 和独立模型试算纳入发行。HTTP 按实际监听端口校验 Host 及来源，后台扫描为前台保留名额。

本版对两张各 25,000 行的台账核验了插行、删除、相对移位和数值变化。金额容差保持精确差额，规则 1 的核查包可按原语义重跑。独立复核覆盖三份 ODS、传统批注的 Excel 另存重开、目标求解和双变量结果，以及两表 126 条明细的分页输出。[本版说明](../releases/1.12.2.md) · [自动化与原生核验](../../validation/1.12.2/workflow-verification.json)

正式发行在工程门禁中重建 Windows 资源并与已提交的 COFF 逐字节核对，涵盖图标、应用版本及 DPI 清单。从对应 Git 标签生成完整源码，在同一暂存目录核验 Windows 包、源码包和校验清单。[构建方法](../../CONTRIBUTING.md)

## 1.11.0 历史记录

1.11.0 的四向填充、跨工作簿及筛选粘贴、工作表函数与名称补全、整表操作、编辑历史压缩已完成。[版本说明](../releases/1.11.0.md) · [功能核验](../../validation/1.11.0/workbook-editing.json)

发行前的三轮复核覆盖隐藏行列和共享公式、活动工作表、公式录入、粘贴期间切换选区、大表热复制及历史恢复。实际费用报表的 16,602 个公式分四个状态与 Excel 原生结果逐格核对。修改、撤销、重做及保存重开的比较范围和结果见[三轮复核记录](../../validation/1.11.0/prepublication-review.json)。

[编辑操作](../user/editing.md) · [剪贴板](../user/clipboard.md) · [工程设计](xlsx-grid-editing.md)

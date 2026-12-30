# 文档索引

[使用说明](#使用说明) · [开发与维护](#开发与维护) · [各版本验证记录](#各版本验证记录)

## 使用说明

| 文档 | 内容 |
| --- | --- |
| [工作表工具](user/interface.md) | 怎么搜索、筛选、排序和管理本地数据 |
| [文件与格式](user/formats.md) | 能打开哪些文件，如何选择导出范围和格式 |
| [编辑副本](user/editing.md) | 创建副本、撤销修改、恢复草稿和另存文件 |
| [SQL 查询](user/sql.md) | 用 SQL 查表、跨表汇总，或查询在线数据库 |
| [任务与草稿恢复](user/recovery-and-issues.md) | 中断后继续搜索、筛选和导出，找回未保存的输入 |
| [计算器](user/calculator.md) | 用公式和单元格地址计算，查看计算限制 |
| [日期与文本转换](user/conversion.md) | 指定日月顺序，查看哪些值转换失败 |
| [双表对账](user/reconciliation.md) | 设置匹配字段，找出差异并导出完整明细 |
| [命名视图](user/named-views.md) | 保存筛选、排序和显隐设置，重新打开后继续用 |
| [名称与表](user/name-catalogue.md) | 查找定义名称、查看引用范围和定位原表 |
| [数据规则](user/data-rules.md) | 查看当前单元格或整张表的填写规则 |
| [打印预览](user/printing.md) | 按原表的打印区域预览分页和缩放效果 |
| [记录卡片](user/record-card.md) | 逐条阅读宽表记录、复制完整字段和跳回原格 |
| [单元格信息](user/cell-information.md) | 查看原值、类型、公式结果和是否计入统计 |
| [数据画像](user/data-profile.md) | 查看分位数、数值分布和常见值 |
| [相似文本](user/value-clustering.md) | 核对疑似重复的名称，选择要归并的写法 |
| [选区分析](user/selection-quick-analysis.md) | 查看每列的分布、同一行的差额和变化趋势 |
| [导出图表](user/chart-image-export.md) | 保存 PNG 或 SVG，并附上用于核对的数值 |
| [行与大纲](user/row-visibility.md) | 隐藏或显示行，按画面上的顺序导出可见记录 |
| [分析方案](user/analysis-plans.md) | 保存分析设置，换一份数据后核对字段再运行 |
| [多表追加](user/table-composition.md) | 对齐不同工作表的列，追加记录并追溯来源 |
| [数据关联](user/table-relations.md) | 按指定字段匹配两张表，提取匹配和未匹配的记录 |
| [复制与粘贴](user/clipboard.md) | 选择显示值、原始值或公式，复制为文本、Markdown 或 JSON |
| [转置阅读](user/transpose.md) | 把选区的行列互换后阅读，随时跳回原格 |
| [对比快照](user/comparison-snapshots.md) | 保留分析结果，比较不同时间的数值和分类变化 |
| [函数清单](user/functions.md) | 查看可用函数和用法 |

## 开发与维护

| 文档 | 内容 |
| --- | --- |
| [development/architecture.md](development/architecture.md) | 包职责、依赖规则和格式接入方式 |
| [development/frontend-typescript.md](development/frontend-typescript.md) | 前端 TypeScript 五层架构、类型契约、构建与测试规范 |
| [development/localization.md](development/localization.md) | 六语言电子表格术语、数量句式及校对规则 |
| [development/xlsb-compatibility.md](development/xlsb-compatibility.md) | BIFF12 解析、网格呈现边界及原生同源样本复现 |
| [development/reading-benchmarks.md](development/reading-benchmarks.md) | 发行性能基准、测试规模与口径、历史读取实验 |
| [development/office-wps-performance-matrix.md](development/office-wps-performance-matrix.md) | Excel、WPS 同机对照及浏览器实测 |
| [development/ui-stability.md](development/ui-stability.md) | 长表滚动行坐标、右键菜单层级、冻结请求归属与小屏工具栏 |
| [development/ui-design-system.md](development/ui-design-system.md) | 界面令牌、组件、功能区、文案规则和界面检查脚本 |
| [development/windows-race.md](development/windows-race.md) | Windows竞态错误87的复现、原因和检查配置 |
| [development/improvement-progress.md](development/improvement-progress.md) | 调研改进的实际完成状态与后续阶段 |
| [development/xlsx-grid-editing.md](development/xlsx-grid-editing.md) | XLSX 原坐标编辑设计、分段实施路径及验收条件 |
| [development/row-order-and-sort.md](development/row-order-and-sort.md) | 第二阶段行序、外部排序和实际规模验证 |
| [development/reconciliation.md](development/reconciliation.md) | 双来源快照、流式对账和实际验证 |
| [development/named-views.md](development/named-views.md) | 命名视图、确认规则、持久化及验证 |
| [development/recipes.md](development/recipes.md) | F03分析方案、类型守卫、任务和验证边界 |
| [development/analysis-sources.md](development/analysis-sources.md) | 工作区来源范围、共享读取、快照引用及持久化兼容 |
| [development/analysis-tree.md](development/analysis-tree.md) | F08当前层精确聚合、路径展开、任务和验证边界 |
| [development/value-clustering.md](development/value-clustering.md) | F11有界候选分组、类型守卫、确认映射及实际验证 |
| [development/selection-quick-analysis.md](development/selection-quick-analysis.md) | F13来源绑定选区、精确分段累加、配对差额及容量验证 |
| [development/chart-image-export.md](development/chart-image-export.md) | F14共用绘图、SVG记录器、有界精确附件/ZIP及生命周期 |
| [development/cell-explanation.md](development/cell-explanation.md) | F20来源绑定单格解释、真实状态、预算及当前验证 |
| [development/value-distribution.md](development/value-distribution.md) | F19全量分布、精确分位、来源绑定及当前验证 |
| [development/table-composition.md](development/table-composition.md) | F17只读联合来源、显式字段映射、流式追加、工作区及逐格追溯 |
| [development/table-relations.md](development/table-relations.md) | F18两侧关联键、精确膨胀预检、有界提取、共享字段控件及界面验证 |
| [development/task-recovery.md](development/task-recovery.md) | F21任务检查点、来源/规则绑定、确认边界与当前实施状态 |
| [development/transpose.md](development/transpose.md) | F23局部转置、原坐标/类型、公共读取与分页呈现 |
| [development/comparison-snapshots.md](development/comparison-snapshots.md) | F24来源绑定捕获、持久目录和精确比较 |
| [development/relation-export-optimization.md](development/relation-export-optimization.md) | 关联CSV编码复用、流式ZIP与实际规模测量 |
| [development/task-lifecycle-optimization.md](development/task-lifecycle-optimization.md) | 状态锁外发送、导出完成边界与失败对账来源回收 |
| [development/stability-baseline.md](development/stability-baseline.md) | 查询历史容量、恢复准入及双标签页长时HTTP资源基线 |
| [development/search-intents.md](development/search-intents.md) | 搜索取消后重试、显式来源守卫与候选版验证 |
| [development/catalogue.md](development/catalogue.md) | F12按需名称/表对象元数据、记录身份及底层验证边界 |
| [development/data-rules.md](development/data-rules.md) | F15按需源规则、压缩范围、来源绑定任务、只读界面及验证边界 |
| [development/printing.md](development/printing.md) | F22源打印设置、物理分页、来源绑定任务/按页读取及预览边界 |
| [development/record-card.md](development/record-card.md) | F06来源绑定记录读取、宽表字段页、可见行序及容量边界 |
| [development/analysis-comparisons.md](development/analysis-comparisons.md) | F09精确占比、双向累计、非加性聚合与版本/输出方案 |
| [development/source-fidelity.md](development/source-fidelity.md) | 第三阶段富文本、复制及快照、规模证据和后续缺口 |
| [development/visual-validation.md](development/visual-validation.md) | 第三阶段字体/DPI/应用缩放独立组合、真实字形字体及证据边界 |
| [development/conditional-formats.md](development/conditional-formats.md) | 条件格式/DXF、精确读取、网格/复制/HTML验证及XLSX后续设计 |
| [development/upstream-research.md](development/upstream-research.md) | 上游算法、功能和写入方案调研 |

## 各版本验证记录

每份报告只说明当时版本和测试环境下的结果。

| 文档 | 内容 |
| --- | --- |
| [releases/1.27.0.md](releases/1.27.0.md) | 条件格式、图标与数据条、旧版 XLS、公式和导出验证 |
| [releases/1.26.5.md](releases/1.26.5.md) | 跨表视图恢复、搜索进度响应和开表索引一致性 |
| [releases/1.26.4.md](releases/1.26.4.md) | 筛选与命名视图一致性、审计报告重开、快速搜索容量和首屏实测 |
| [releases/1.26.3.md](releases/1.26.3.md) | 大表读取、高级搜索、精确分析与滚动性能 |
| [releases/1.26.2.md](releases/1.26.2.md) | 筛选条件与结果同步、跨标签页内存管理和审计报告校验 |
| [releases/1.26.1.md](releases/1.26.1.md) | 长文本筛选、重复查询、跨标签页缓存与下载完整性 |
| [releases/1.26.0.md](releases/1.26.0.md) | 整列高级筛选、查询恢复、导出校验与界面优化 |
| [releases/1.25.7.md](releases/1.25.7.md) | 全仓代码审计：格式解析、SQL 与精确聚合、编辑副本、公式求值及前端托盘加固 |
| [releases/1.25.6.md](releases/1.25.6.md) | SQL 固化结构/类型与分页 CRC32C 校验、分段下载归并与发行门禁收据 |
| [releases/1.25.5.md](releases/1.25.5.md) | SQL 固化回放与分段下载、上传指纹和 CSV 错误坐标 |
| [releases/1.25.4.md](releases/1.25.4.md) | R14–R18 修复、前后端职责拆分与全栈性能优化 |
| [releases/1.25.3.md](releases/1.25.3.md) | SQL 完整性、工作簿速度和最终交付验证 |
| [releases/1.25.2.md](releases/1.25.2.md) | 固化分页、工作区校验、原生下载和综合性能 |
| [releases/1.25.1.md](releases/1.25.1.md) | SQL 审计、在线结果固化与流式导出 |
| [releases/1.25.0.md](releases/1.25.0.md) | 跨表 SQL、结果复用与浏览器性能 |
| [releases/1.24.1.md](releases/1.24.1.md) | SQL 与浏览性能实测 |
| [releases/1.24.0.md](releases/1.24.0.md) | SQL 与浏览器性能 |
| [releases/1.23.1.md](releases/1.23.1.md) | 大表性能、正确性及测量审计 |
| [releases/1.21.1.md](releases/1.21.1.md) | 全量六语言译文审校、复数扩展与本地化代码优化 |
| [releases/1.21.0.md](releases/1.21.0.md) | 六种界面语言、粗边框修复与发布验证 |
| [releases/1.20.3.md](releases/1.20.3.md) | 数据引擎性能与大型台账验证 |
| [releases/1.20.2.md](releases/1.20.2.md) | 界面控件统一样式、超链接已访问变色与提示文案清理 |
| [releases/1.20.1.md](releases/1.20.1.md) | 运行时响应契约、网格尺寸保存与选区分析 |
| [releases/1.20.0.md](releases/1.20.0.md) | 前端 TypeScript 迁移与交互回归 |
| [releases/1.19.1.md](releases/1.19.1.md) | 工作表视口、分组聚合与缓存兼容性 |
| [releases/1.19.0.md](releases/1.19.0.md) | 后台条件统计、内核拆分与综合性能基线 |
| [releases/1.18.1.md](releases/1.18.1.md) | 条件格式定义名称、共享统计索引及 Excel 对照 |
| [releases/1.18.0.md](releases/1.18.0.md) | 条件格式、选区高亮、模块拆分与审计修复 |
| [releases/1.17.2.md](releases/1.17.2.md) | 快照容量与删除、采集证据导出、暂存恢复和首页复制 |
| [releases/1.17.1.md](releases/1.17.1.md) | 数据库快照留存与核验、XLSB 同源样本和兼容性矩阵 |
| [releases/1.17.0.md](releases/1.17.0.md) | XLSB、RAR、在线数据库、依赖升级和验收范围 |
| [releases/1.16.1.md](releases/1.16.1.md) | 滚动中的真实文字、样式和点击定位，以及冷跳转和三轮性能对照 |
| [releases/1.16.0.md](releases/1.16.0.md) | 全量搜索、传输历史修复、启动恢复进度与发行性能基准 |
| [releases/1.15.0.md](releases/1.15.0.md) | 受限恢复、后台任务管理、磁盘空间核验及前端优化 |
| [releases/1.14.0.md](releases/1.14.0.md) | 跨电脑来源重定位、加密备份、事务迁入与后台任务 |
| [releases/1.13.4.md](releases/1.13.4.md) | 浏览器会话回收、独立计算原生对照及本地数据管理 |
| [releases/1.13.3.md](releases/1.13.3.md) | 选框与表格线、公式栏、工作表标签及选区统计 |
| [releases/1.13.2.md](releases/1.13.2.md) | 双布局、托盘及 Windows 长短路径缓存清理 |
| [releases/1.13.1.md](releases/1.13.1.md) | 已撤回的双布局源码候选与路径问题 |
| [releases/1.13.0.md](releases/1.13.0.md) | 选项卡功能区、窄窗操作、护眼预设与选区显示 |
| [releases/1.12.2.md](releases/1.12.2.md) | 正式双包与多工具路径兼容 |
| [releases/1.12.1.md](releases/1.12.1.md) | 核查工作流及 Windows 资源一致性正式版 |
| [releases/1.12.0.md](releases/1.12.0.md) | 主键版本比较、金额容差、ODS、批注交换和分页底稿 |
| [releases/1.11.0.md](releases/1.11.0.md) | 填充柄、跨簿粘贴、公式补全、工作表管理与历史压缩 |
| [releases/1.10.1.md](releases/1.10.1.md) | 公式点选、拖选与跨表引用、函数提示和行列高亮延伸，本地试用 |
| [releases/1.10.0.md](releases/1.10.0.md) | 指定和相对日期透视筛选、区域移动、表尾扩展与公式录入 |
| [releases/1.9.1.md](releases/1.9.1.md) | 合并与数组、透视对象、剪贴板和标签页进度 |
| [releases/1.9.0.md](releases/1.9.0.md) | 工程整理、组件升级和 GitHub 发行 |
| [releases/1.8.20.md](releases/1.8.20.md) | 长表滚动间歇空白根因修复、验证及公开发行 |
| [releases/1.8.19.md](releases/1.8.19.md) | 1.8.19的功能汇总、验证及公开发行结果 |
| releases/ | 历次性能及验证报告，按版本保留 |
| [CHANGELOG.md](CHANGELOG.md) | 按版本累积的变更记录 |
| validation/（源码仓库） | 自动检查的公开收据；private 子目录不提交 |

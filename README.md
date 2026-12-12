# ExcelLens 1.26.0

[![Release](https://img.shields.io/github/v/release/habacat/ExcelLens?style=flat-square&color=1f6feb)](https://github.com/habacat/ExcelLens/releases/latest)
[![Platform](https://img.shields.io/badge/platform-Windows%2010%2F11%20x64-0078d4?style=flat-square)](https://github.com/habacat/ExcelLens/releases/latest)
[![Go](https://img.shields.io/badge/built%20with-Pure%20Go%20(Zero%20CGO)-00add8?style=flat-square)](go.mod)
[![License](https://img.shields.io/badge/license-MIT-2ea043?style=flat-square)](LICENSE)

ExcelLens 是 Windows 上的本地表格工具。可以在大表里查一笔流水，按机构汇总金额，或把两份清单放在一起找差异。打开文件时只读原件，需要修改时另存副本。

[下载 Windows 版](https://github.com/habacat/ExcelLens/releases/latest) · [支持的格式](docs/user/formats.md) · [使用说明](docs/README.md) · [版本记录](docs/CHANGELOG.md)

## 快速开始

1. 在 Windows 10 或 11 x64 上解压完整发行包，运行 `ExcelLens.exe`。无需安装 Excel、WPS 或开发工具。
2. 把文件拖进窗口。大文件可能先显示前几行，等索引建好后再做整表查询。下次打开同一份未改动的文件时，可以复用索引。
3. 按 `Ctrl+F` 搜内容，点结果跳回原格。找不到某个工具时按 `Ctrl+K`，输入「对账」「SQL」或工作表名。

## 常用操作

| 想做什么 | 从哪里开始 |
| --- | --- |
| 只看满足条件的记录 | 按 `Ctrl+Shift+L`，点列标题的箭头。[列筛选和高级查询](docs/user/interface.md#查找还是筛选) |
| 查两份明细为什么对不上 | 打开「双表对账」，指定匹配字段和要比较的金额。[核对方式](docs/user/reconciliation.md) |
| 跨表汇总、去重 | 进入 SQL，先试 `SELECT * FROM sheet LIMIT 20`。[查询示例](docs/user/sql.md) |
| 做透视表、图表和仪表板 | 打开「数据分析」，选择来源、分组字段和指标。[保存和复用分析方案](docs/user/analysis-plans.md) |
| 导出选区或全部筛选结果 | 按 `Ctrl+Shift+E`，先核对范围，再选格式。[导出与公式结果](docs/user/formats.md#选择导出范围和格式) |
| 修改数据并保存新文件 | 在「编辑副本」中检查可编辑内容，确认修改后另存。[可编辑范围](docs/user/editing.md) |
| 接着做上次中断的工作 | 开始任务前勾选「保留进度」，下次从「任务恢复」继续。[恢复方法](docs/user/recovery-and-issues.md) |

## 支持的数据格式与数据源

- 可查看 XLSX、XLSM、XLSB、XLS（包括用 HTML 表格保存的 .xls）、ODS、CSV、TSV、TXT 和 SQLite，也可以[浏览压缩包里的表格](docs/user/formats.md)。
- 本地文件可离线处理。需要访问 MySQL、MariaDB、PostgreSQL、Oracle、SQL Server 或 ClickHouse 时，可使用[在线数据库查询](docs/user/sql.md#在线数据库查询)。
- XLSB 只读。XLSX、XLSM、CSV 和 TSV 通过内容检查后可以创建编辑副本。

**核对金额时请留意原表类型。** Excel 中存成文本的 `00123` 保留前导零，存成文本的金额也不会自动加进数值合计。对某个格子有疑问时，打开[单元格信息](docs/user/cell-information.md)查看原值和类型。

## 性能基准与对比矩阵

[1.26.0 版本说明与验证范围](docs/releases/1.26.0.md) · [性能测试方法](docs/development/reading-benchmarks.md) · [历次 Excel 和 WPS 同机对照](docs/development/office-wps-performance-matrix.md)

## 从源码构建与开发

Go 版本见 [go.mod](go.mod)，依赖源码随 `vendor/` 提供。首次开发请按[贡献与验证流程](CONTRIBUTING.md)准备 Node.js 并运行 `npm ci`。生产程序不依赖 Node.js。

```powershell
go run ./tools/project check
go run ./tools/project check -race
.\build.ps1
```

竞态检查需要 C 编译器，Windows 发布构建还需要 UPX。另见[包职责](docs/development/architecture.md)和[安全说明](SECURITY.md)。

## 开源协议

ExcelLens 使用 [MIT 许可证](LICENSE)。[第三方组件许可](THIRD_PARTY_NOTICES.txt)

# 发行性能基准

1.16.0 起，正式构建以同一组确定性合成文件运行下表。每个读取规模使用新的服务、缓存及浏览器配置。计时包括本机页面和真实读取接口，操作系统文件缓存沿用机器当时状态。首个可见数据格和整屏覆盖分别记录。每组运行一次，跨版比较需同时核对主机、系统、工具链、浏览器、测试代码及样本摘要。

| 场景 | 规模 | 记录或核对 |
| --- | --- | --- |
| CSV／XLSX | CSV 100 万、500 万、1,000 万行；XLSX 10 万、50 万、100 万行 | 选择文件至首个数据格、首屏覆盖、索引请求至完成响应、服务峰值工作集 |
| 滚动 | 百万行 CSV 连续 60 秒 | 浏览器动画帧率、P95 间隔、网格节点与占位层均缺失的帧数、DOM 覆盖状态 |
| 全量搜索 | 500 万行 CSV 中一个机构 | 服务完成时间、CSV 流读取核验用时、每条命中的源坐标 |
| 双表对账 | 两份各 100 万条的合成台账 | 完成时间、数据目录新增逻辑字节的采样峰值、逐类记录数 |
| 多页 | 10、30、64 个独立标签页，每页打开同一份 501 行工作簿 | 并发状态请求的 P95、服务及浏览器工作集和句柄数 |
| 关闭与回收 | 100 轮实际打开、关页并通过任务中心释放 | 每 10 轮采样服务工作集和句柄 |
| 编辑并保存 | 10 万行双表 XLSX | 保存及应用内核验用时、目标值/样式、其他单元格、合并、冻结、跨表公式及部件 |

多进程浏览器的工作集之和包含共享页的重复计数。历史基准仅在测量条件一致时计算差值。24 小时长跑不在发行流程中。

```powershell
node tools/bench/release.cjs --smoke
node tools/bench/release.cjs --out=validation/1.16.0/private/run.json --save-baseline=validation/1.16.0/performance-baseline.json
```

脚本按场景增量写入 JSON。样本使用前后逐一核对 SHA-256，断言失败会终止发布。完整候选基准可签入源码，标签构建会重新测量。发行附件 `ExcelLens_<版本>_Performance.json` 含该提交的实际指标和可比基准差值，SHA-256 随包提供。单场诊断可使用 `--only=reading`、`reconcile`、`tabs`、`lifecycle` 或 `edit`。[1.16.0 候选基准](../../validation/1.16.0/performance-baseline.json)

## 开表分段复测

用 `go build -o <输出文件> ./tools/uiprobe` 分别构建待比较的两个版本。下例在仓库根目录执行，假设两个程序已放在 `artifacts`。工具只校验 `fixtures.py` 的三列合成数据。每次启动独立服务和 Chrome 配置，按旧、新及新、旧交替，不清空系统文件缓存。

```powershell
python tools/bench/fixtures.py csv artifacts/ledger.csv 1000000
node tools/bench/open_stages.cjs artifacts/ledger.csv 1000000 7 750 artifacts/before.exe artifacts/after.exe
```

把 `750` 改为 `0` 可测启动即选文件。非零值表示首页字体就绪、经过两帧后再等相应毫秒数才选择文件。每行输出一份 JSON，含输入摘要、各请求起止、索引就绪、首屏覆盖及下一动画帧。`responseMs` 为首字节时间点，取消请求可能为空。布局与样式重算是浏览器累计值。请求会与浏览器工作重叠，不能直接相加。下一动画帧只提供绘制时机参考。服务内部分段属于单独插桩诊断，不在这个脚本中估算。

## 1.19.0 综合基线

1.19.1 在这套矩阵中增加六组生产读取入口测量。条件视口每次读取 80 行、48 列，分别按每列有值和每七列有值生成，逐行检查 B 列样式。源行定位在同一份 8,192 行工作表上测试单点、连续正向／反向各 80 行和八个分散坐标，逐一核对行号、列号及原值。每组三轮记录耗时、分配字节和分配次数。另用同一份测试代码对 1.19.0 和本版进行四轮交替测量。[跨版对照](../../validation/1.19.1/viewport-performance.json)

超长工作表会压缩浏览器的物理滚动范围。测量使用网格公开的缩放比例换算逻辑位移，再用源坐标和样本原值验证命中位置。每条条件轨迹记录实际逻辑纵向位移及当时的比例；后端每一轮独立保留结果，即使后续浏览器场景失败也可定位。

正式构建使用第二版报告格式。上表的七类通用场景继续运行，另外测量以下条件格式工作负载。操作系统文件缓存保持当时状态，“冷建”指隔离的应用缓存。普通滚动、条件格式滚动及逐格 Go 微基准各自有独立口径。

| 工作负载 | 重复与口径 | 输出与核对 |
| --- | --- | --- |
| 100 万行，1 万／50 万个键 | 每组 3 轮新进程和独立缓存，交替执行顺序 | 行索引、统计准备、首次视口、重开索引及重开后首个视口，各阶段分别计时 |
| 六种条件统计规则 | 每次冷建后 16 个分散视口，每视口 20 行、120 个命中样式 | 每组 48 个暖视口样本的中位数和 P95，核对物理坐标、样式、缓存复用与原件摘要 |
| 筛选和多列排序 | 从百万行 CSV 挑出同一机构记录，显式按金额数值降序、固定宽度编号文本升序排列 | 筛选排序耗时、16 次跳页的中位数／P95、峰值内存与额外磁盘占用；完整核对排序后的 10,000 条记录、源行号、金额和前导零编号 |
| 条件格式浏览器 | 2,400×48 多策略有色工作簿及百万行台账。逐段按墙钟位移，包含正向、反向与跳转，宽表另有横向阶段 | 首次可交互、完整着色、前台命中、FPS、P95／P99、落定延迟、文本及条件就绪率、服务峰值工作集、数据目录逻辑字节、句柄 |
| 合成像素 | 有色工作簿的原格式录屏与同坐标落定后的画面逐像素比较，计时对照另跑 | 报告符合调色板的有效像素、样式正确率和白闪。无适用规则或无可采样帧的比例记为空 |
| 单格条件求值 | 使用原生 Excel 对照样本中的相对引用规则，3 轮 | 纳秒、分配字节、分配次数与原始各轮值。该耗时不含 XML 解码和磁盘读取 |
| 单元格读取与样式 | 同一 80×8 视口分别读取普通内联文本与四片段富文本，各测试样式开／关，3 轮 | 四种组合分别记录每视口的纳秒、分配字节及分配次数 |

完整矩阵可用 `node tools/bench/release.cjs --out=validation/1.19.0/private/run.json --save-baseline=validation/1.19.0/performance-baseline.json` 重建。快速诊断使用 `node tools/bench/release.cjs --smoke --only=conditional`。诊断结果不会登记为发行基线。仅在主机、工具链、测量代码、样本摘要、数据规模和重复次数均一致时计算跨版本差值。

正式候选的完整原始轮次、微基准、资源与像素数据可在[1.19.0 综合基线](../../validation/1.19.0/performance-baseline.json)中查看。

## 1.23.1 热点剖面

同一台 i7-9750H 上，分别对 8 列百万行 CSV 搜索与冷筛选、带布局的 XLSX 宽表索引、四分片六指标透视、10 万行双表 XLSX 编辑保存采集 Go CPU 与分配剖面。将生产调用栈与逐行源码核对，区分夹具生成、并发工作线程与实际交互等待。百万行冷筛选的单次分配样本由 41.31 MB 降到 18.34 MB。八列稀疏搜索的独立 CPU 采样耗时波动，端到端数据另外保留。六组服务 A/B 和 25 场景的统计口径见[审计收据](../../validation/1.23.1/workflow-verification.json)。

例如，在已有的本机验证目录执行下列命令，查看采样热点和分配来源。使用相同工具链、样本、工作线程数与测试时间，避免在采集性能时运行其他构建。

```powershell
$dir = 'validation/1.23.1/private/profiles'
New-Item -ItemType Directory -Force -Path $dir | Out-Null
go test -c -o "$dir/workbook.test.exe" ./internal/workbook
& "$dir/workbook.test.exe" '-test.run=^$' '-test.bench=^BenchmarkScaleCSV1M$/^filter-sort2-cold$' '-test.benchtime=4s' '-test.benchmem' "-test.cpuprofile=$dir/filter.cpu" "-test.memprofile=$dir/filter.heap"
go tool pprof -top "$dir/workbook.test.exe" "$dir/filter.cpu"
go tool pprof -top -alloc_space "$dir/workbook.test.exe" "$dir/filter.heap"
```

## 与 Office Excel、WPS 表格同机性能对照

2026-12-02 在同一 Windows 10 x64（Intel Core i7-9750H / 64 GB / Go 1.27.4）机器上，使用 `tools/bench/compare_office_wps.py` 对 ExcelLens 1.23.0（含优化前基线与两轮系统优化及边界审计加固后工作树）、Microsoft Excel 16.0.20326.20318（64 位）与 WPS 表格 12.1.0.28043（32 位）完成 9 个类别、25 个场景（启动空载、10 万至 500 万行 CSV、10 万至 100 万行 XLSX 与宽表、BIFF12 XLSB、可见界面端到端打开、查询/透视/筛选排序、16 位以上大精度与前导零、20 万公式、20 万条件格式、10 万行编辑保存保真及 4 份匿名化真实企业样本）的隔离进程实测。两轮优化后的 ExcelLens 在多项同机测量中耗时下降（例如 100 万行 XLSX 首次全量索引由 3.25 秒降至 483.4 ms、500 万行 CSV 索引由 9.35 秒降至 982.0 ms、50 万行 XLSX 末行搜索由 1,494 ms 降至 39.1 ms、筛选与双列排序由 2,071 ms 降至 77.5 ms、100 万行 CSV 5 指标精确透视由 3.15 秒降至 138.7 ms、20 万行条件格式总计由 1,585 ms 降至 208.4 ms、10 万行 XLSX 编辑保存与全包核验由 7.26 秒 / 250.8 MB 降至 457.9 ms / 52.6 MB）。完整优化前后矩阵、双口径内存记录与适用边界见 [Office Excel 与 WPS 表格性能对比矩阵](office-wps-performance-matrix.md)，脱敏机器可读收据见 [office-wps-benchmark.json](../../validation/1.23.0/office-wps-benchmark.json)。

## 1.8.19 历史读取实验

2026-11-17，ExcelLens 1.8.19。测试使用项目自带的`tools/largeprobe`，通过实际工作簿读取接口计时。

### 环境与数据

| 项目 | 配置 |
| --- | --- |
| 系统 | Windows 10 x64，19045 |
| 处理器 | Intel Core i7-9750H，6核12线程 |
| 内存 | 64GB |
| 磁盘 | NVMe固态硬盘 |
| 工具链 | Go 1.27.3 |
| 文件 | UTF-8 CSV，3列：编号、金额、分组 |
| 行数 | 1,000,000及5,000,000行，包含1行表头 |
| 统计方式 | 每组3轮，各操作取中位数 |

工具生成前导零编号、固定金额及分组文字。每轮使用新的文件和独立的应用缓存目录；文件生成后开始测试，操作系统文件缓存保持系统默认状态。重复打开和随机读取复用该轮已经建立的索引。

### 结果

| 文件规模 | 文件字节数 | 首次打开并建立索引 | 复用索引再次打开 | 随机读取100个区域 |
| --- | ---: | ---: | ---: | ---: |
| 100万行 × 3列 | 34,997,991 | 807ms | 73ms | 52ms |
| 500万行 × 3列 | 174,989,991 | 3034ms | 276ms | 44ms |

每个随机区域为80行 × 3列，计时包含100次读取的总耗时。工具逐阶段计时，并按既有探针逻辑在阶段前后执行垃圾回收；测试对象是工作簿读取接口，浏览器绘制有独立的界面测试。

各轮数据、文件SHA-256和运行条件见[机器可读结果](../../validation/1.8.19/reading-benchmarks.json)。每轮均核对文件内容和行数，测试结束后的源文件摘要与生成后相同。

### 复现

在仓库根目录执行，三个轮次分别使用新的输出目录：

```powershell
foreach ($round in 1..3) {
    go run ./tools/largeprobe -rows 999999 -out "validation/1.8.19/private/read-csv-1m-$round"
    go run ./tools/largeprobe -rows 4999999 -out "validation/1.8.19/private/read-csv-5m-$round"
}
```

`-rows`指定表头之外的数据行数。工具同时核对搜索、筛选、分组和完整CSV写出，详细结果保存到每个输出目录的`result.json`。原始生成文件和缓存位于忽略目录，公开结果只保留当前版的测量数据。

## 滚动渲染专项

主区最多并发三次读取，预测读取最多占两路。每次预测按滚动方向、逻辑像素速度、可视宽高和近期读取与提交耗时计算，最多排入 12,000 个单元格，并按近期每格字节估算进一步缩小范围。主区结构化缓存最多 32 块、估算 24 MiB，冻结区另有 6 MiB。超过缓存预算的单块可供当前视口使用。挂载窗口按实际可见行列和文字溢出计算，离屏复用池最多保留 384 个格。样式位图按工作表坐标分块复用，最多 48 块，共用 4,194,304 个物理像素。普通数字格可以复用已验证的样式及边框，源值和可点击坐标逐格绑定。服务及浏览器的实际工作集另外测量。

从待比较的两份源码分别构建 `./tools/uiprobe`，在同一台机器用同一份 `render_perf_qa.cjs` 依次运行。两个输出放在同一目录，脚本会核对工作簿摘要。每版默认三轮，每轮在 1120 × 780 CSS 像素、100% 和 125% 工作表缩放下，分别启动隔离 Chrome 采集计时和截图。测试文件含 1,600 行、96 列、七种底色、四种边框、合并、公式及富文本。轨迹按经过时间推进，包含连续纵移、高速纵移、高速横移、反向移动和一次远距跳转。

```powershell
$env:QA_UIPROBE=(Resolve-Path artifacts/qa/before.exe).Path
node tools/qa/render_perf_qa.cjs artifacts/qa/scroll/before.json
$env:QA_UIPROBE=(Resolve-Path artifacts/qa/after.exe).Path
node tools/qa/render_perf_qa.cjs artifacts/qa/scroll/after.json
node tools/qa/compare_scroll.cjs artifacts/qa/scroll/before.json artifacts/qa/scroll/after.json artifacts/qa/scroll/comparison.json
```

- 合成帧以数据区外的像素标记绑定实际滚动坐标。每条轨迹从收到的合成帧中选取首、中段和末段最多四个位置，回到相同坐标等内容稳定后逐像素比较。分母是稳定图中能确认为源填充或边框颜色的像素，排除文字和抗锯齿过渡色。记录同色面积、异常纯白面积及单帧最大白块总面积。中性占位单独反映在缺失的真实样式覆盖中。
- 计时轮在最多九个分布点核对实际鼠标命中元素的坐标和源显示值。独立的 `tools/qa/scroll_state_qa.cjs` 通过 Chromium 输入接口在正向和反向滚动中点击格子，检查实际点击坐标、选区地址和公式栏。此专项还在读取挂起时检查状态栏和两种主题下的网格底色。停止输入后计至内容核对成功且主网格覆盖当前位置。记录每条连续轨迹的 FPS、P95、P99 帧间隔。单次跳转报告呈现延迟。汇总表中的 P95、P99 是各轮、各缩放各自分位数的中位数。
- 缓存命中率为需要更新挂载窗口时，已经返回的结构化数据能直接满足前台查找的比例。取消率取 DevTools 实际报告的已取消工作表请求数除以发出的工作表请求数。逐帧采集 JS 堆、已挂载格数及缓存估算，另读取独立服务和 Chrome 渲染进程的生存期工作集峰值。
- 常规发行的 60 秒 CSV 测量保留其历史口径。其中 `emptyFrames` 统计页面同时缺少网格节点和占位层的次数。样式覆盖与白块面积使用上面的截图专项。

## 1.19.1 发行基准结果

干净候选 `660fbb2` 已完成全部综合测量。百万行、1 万／50 万个键的统计准备中位数分别为 4.38 秒、13.35 秒，每组 48 个暖视口的中位数分别为 2.99 毫秒、2.20 毫秒。百万行样本在 5.24 秒可操作，10.76 秒完成条件着色。报告包含新增六组读取的各轮时间与分配。 [本版综合基线](../../validation/1.19.1/performance-baseline.json)

## CPU 与数据引擎配对基准

2026-11-28 在 Windows 10 19045、Intel Core i7-9750H、Go 1.27.4 上，将 `6616a1a` 的引擎与本次工作树配对。两端使用同一版测量代码，`GOAMD64=v1`、`CGO_ENABLED=0`、`GOMAXPROCS=4`。每项 8 对，交替先跑基线和候选，无并行计时。表中两列耗时各取中位数，变化取每对耗时比的中位数。操作系统文件缓存按当时状态使用。

| 测量 | 基线 | 优化后 | 配对耗时变化 | 变快对数 |
| --- | ---: | ---: | ---: | ---: |
| 10 万行 CSV，真实 HTTP 上传至最后一次筛选读回 | 762.7 ms | 478.0 ms | −37.4% | 8/8 |
| 其中全文搜索 | 225.4 ms | 52.5 ms | −78.1% | 8/8 |
| 其中冷筛选及两次读回 | 180.7 ms | 134.2 ms | −23.0% | 8/8 |
| 其中热列缓存换条件筛选及两次读回 | 95.8 ms | 39.4 ms | −54.0% | 8/8 |
| 16384 行 TXT，仅解析管道分隔及带引号的字段 | 13.40 ms | 10.94 ms | −22.7% | 8/8 |
| 1800 × 80 工作表 XML 建行索引 | 88.06 ms | 67.56 ms | −15.6% | 6/8 |
| 65536 行混合位图，反复核对正向和反向定位 | 302.7 µs | 241.2 µs | −20.9% | 7/8 |
| 8 个财务文本的精确解析，含编号与非数值 | 5.34 µs | 3.44 µs | −35.6% | 8/8 |
| 5000 行交叉汇总，单项求和／同字段六指标 | 28.09／35.40 ms | 16.32／18.85 ms | −41.8%／−47.4% | 各 8/8 |

每次 HTTP 测量启动独立的真实服务，使用空数据目录和字节相同的 7,700,005 字节 CSV。检验末行搜索命中、两次筛选结果数、首末匹配的源行号、前导零编号及超过二进制浮点精度的金额原文。操作系统报告的进程峰值工作集中位数为 47.07 → 46.96 MB，8 对中各有 4 对上升和下降。Go 基准中的 B/op 衡量一次操作累计分配量。独立 CSV 解析长轮仅 4/8 变快，4096 行 XLSX 的打开、索引、搜索和读回也仅 4/8。1000 个唯一分组的聚合为 4/8。三种场景均未观察到稳定提速。[HTTP 原始收据](../../validation/1.20.2/cpu-engine/final-http.json) · [工作簿逐对记录](../../validation/1.20.2/cpu-engine/final-engine.json) · [纯解析长轮](../../validation/1.20.2/cpu-engine/text-parse.json) · [位图](../../validation/1.20.2/cpu-engine/bitmap.json) · [计算](../../validation/1.20.2/cpu-engine/final-calculations.json)

### 热点与取舍

- 原始 CSV 工作流采样中，搜索占累计 CPU 的 29.4%，两次筛选占 25.0%。热筛选仍花费 34.7% 做数字解析。现在按源类型选择数字比较。对适合的不可变列字典只判定一次每个取值，再沿连续编码每 64 行构造掩码。排序、数值语义或高基数使该路径不适用时，复用逐格筛选。查询掩码表每个字典值占 1 字节，最多 32 个已有字典、每个 4096 项。列缓存继续执行每列 64 MiB、合计 96 MiB 的上限。[各阶段 pprof 与摘要](../../validation/1.20.2/cpu-engine/profiles.json)
- 外部行缓存搜索在结构检查时匹配普通文本。有类型的格仍核对原值和显示值。编号、标点及基本汉字的字面查询复用 Go 标准库子串搜索，由工具链按架构和 CPU 特性选择实现。大小写有关的查询仍按原规则匹配。单独开关字面搜索后，编号和汉字查询的配对耗时分别下降 63.8% 和 68.4%，均为 8/8。位图采用连续小端字读取，`math/bits` 在本机 v1 构建按运行时 POPCNT 能力分派。[字面查询独立对照](../../validation/1.20.2/cpu-engine/literal.json)
- XML 标签名直接与字符串常量比较。管道 TXT 在 `encoding/csv` 借出的记录上做已有的去空格处理，配对长轮每次分配 4.20 → 2.89 MB。精确数值路径在系数和小数尺度可表示时直接构造 `big.Rat`，其余继续按任意精度解析。透视先计算各分组交叉格，再合并精确总和、计数和极值。平均数保持权重。去重集合在扫描每条来源记录时计入原预算，超限当行立即终止。[精确计算对照](../../validation/1.20.2/cpu-engine/final-calculations.json)
- Go 1.27 的 `simd` 和 `simd/archsimd` 均为编译时实验。本机实编 `GOEXPERIMENT=simd`，用 `archsimd.X86.AVX2()` 检测指令集、八通道比较字典编码，并用通用循环处理尾段。与相同实验工具链下的通用版本配对，热筛选仅 5/8 变快，完整 CSV 流程仅 3/8。便携 `simd.Uint32s` 原型用同一组连续编码和掩码测试，热筛选配对增加 6.6%（仅 1/8 变快），CSV 全流程增加 2.2%（2/8）。另用基线 CSV 完整工作流的 CPU profile 训练 PGO，对最终代码的 CSV、TXT 流程分别增加 7.0% 和 7.1% 配对耗时。再用相同 CSV 训练结果验证 131072 行 TXT（训练样本的八倍），5/8 对变快，累计分配 58.50 → 65.08 MB。本轮交付沿用默认 Go 构建。原始 CPU 采样、实验覆盖文件与探针在 `validation/1.20.2/private/cpu-engine/`。[AVX2 对照](../../validation/1.20.2/cpu-engine/avx2.json) · [便携 SIMD 对照](../../validation/1.20.2/cpu-engine/portable-simd.json) · [最终 PGO 对照](../../validation/1.20.2/cpu-engine/final-pgo.json) · [PGO 独立规模复测](../../validation/1.20.2/cpu-engine/pgo-holdout.json) · [Go 1.27 发布说明](https://go.dev/doc/go1.27) · [Go PGO 指南](https://go.dev/doc/pgo)

### 指令集与兼容性验证

本机 `GOAMD64=v1` 二进制的反汇编中，子串查找读取 Go 运行时 CPU 能力位，位图定位在 `POPCNTQ` 前检查 `runtime.x86HasPOPCNT`。Windows 的 Go 1.27.4 不在 CPU 初始化前读取环境变量，单独设置 `GODEBUG=cpu.all=off` 时探针仍报告 AVX2 可用。为实际执行回退，在测试专用 `go -overlay` 中把 `cpu.all=off` 交给工具链原有的 `cpuinit`。工作簿、位图与聚合测试进程均先读取并断言 AVX2、SSE4.2 和 POPCNT 为 false。AVX2 和便携 SIMD 原型的差分也在相同能力位下通过。生产构建使用原工具链。[能力位与每组测试](../../validation/1.20.2/cpu-engine/fallback.json)

逐格差分覆盖 Unicode 全表小写映射、编号、金额、空格与缺失格、65 行边界附近的恢复及损坏缓存。金额另与 `math/big` 的参考值逐一比较，2500 条交叉汇总与逐条累加参考核对每个指标的原始精确值和计数。位图读写的两组 fuzz 共执行 186254 次。Windows 和 Linux 的 amd64/arm64 及 macOS arm64 五项无 CGO 单文件构建均完成，Windows amd64 实跑版本入口。其余四项为交叉编译核验。全仓标准检查与 Windows 竞态检查均通过。[差分与 fuzz 收据](../../validation/1.20.2/cpu-engine/differential.json) · [构建收据](../../validation/1.20.2/cpu-engine/platforms.json) · [标准门禁](../../validation/1.20.2/cpu-engine/check.json) · [竞态门禁](../../validation/1.20.2/cpu-engine/check-race.json)

### 复测

两端分别编译 `go test -c -pgo=off -o <输出> ./internal/workbook`，按同样方式编译 `./internal/analysis`、`./internal/rowindex`。HTTP 探针使用 `go build -pgo=off -o <输出> ./tools/uiprobe`。基线工作树也要使用候选的 `engine_bench_test.go`、确定 ZIP 条目顺序的 `source_metadata_test.go`、`decimal_bench_test.go`、`aggregation_bench_test.go` 和 `row_projection_bench_test.go`。原始 JSON 包含二进制 SHA-256、逐对顺序、时间和分配量。

```powershell
python tools/bench/engine_pairs.py before.exe after.exe --bench '^BenchmarkEngineLedger$' --benchtime 450ms --pairs 8 --out ledger.json
python tools/bench/engine_http.py probe-before.exe probe-after.exe --rows 100000 --pairs 8 --out http.json
go test ./internal/workbook -run '^$' -bench '^BenchmarkEngineLedger$/^csv$/^workflow$' -benchtime 2s -cpuprofile workflow.cpu
go tool pprof -top workflow.cpu
```

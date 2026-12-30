# 包职责与依赖

服务路由由工作簿、查询、编辑、导出、分析、双表核查、任务恢复及检查工具分别注册。查询控制器持有该工作簿的索引、搜索、筛选结果、可见行租约以及定位与筛选选项缓存。编辑控制器按标签保留已核验的布局和源格，所有标签共享一个只读计算修订。导出控制器持有每页的任务与下载历史。工作簿会话在新来源可见前将旧登记表分离，释放锁后再等工作退出。切换过程中为新工作簿建立的任务和核查附件有自己的生命周期。

所有标签页共用两个查询名额和两个索引名额。进入后台查询池的全表扫描共用其中一个查询名额，后台建索引共用一个索引名额。第二个名额可供前台定位和打开工作表使用。只有后台任务时，同类扫描也会排队。已索引工作表的普通滚动直接读取行窗口。

同一工作簿内，前台读盘与后台建索引共用 `installSheetIndex`。索引文件落盘后，后台可能仍在保存布局。两条路径都返回最先发布的索引对象，重复候选自行释放映射。这样已绑定的行视图在首屏读取时仍能通过原有的来源、索引和筛选身份校验。

项目保留一个 Go module。`cmd/` 负责启动，`internal/` 按职责分包；源码跟随职责和测试放置，不按版本复制代码。文档归档不会改变用户文件、指纹、索引或分析工作区。

```text
cmd/excellens              启动、单实例、托盘与本机服务装配
internal/formats           格式支持名单、源类型语义、容量和显示能力
internal/i18n              界面语言匹配、离线消息目录及可本地化的诊断
internal/valueconv         显式日期/时间解析；只处理调用方给出的短文本
internal/querycache        跨会话查询缓存与已发布结果的字节预算
internal/sourceview        声明式来源范围、筛选/排序和显隐设置；不读工作簿
internal/conditional       条件表达式求值引擎、成本规划与滑动窗口、完整性校验统计磁盘索引及跨工作簿容量预算
internal/excelformula       两种 Excel 日期系统、精确十进制、精确舍入、Unicode 折叠、文本通配符和二进制累加
internal/rowindex          高性能行偏移索引、mmap、临时查询文件配额、RowOrder/RowSet、行列显隐、RowProjection 与外部归并排序
internal/styles            OOXML 样式表与主题色解析、差异样式与富文本字体、数字/会计/定点十进制/Excel 日期格式化及系统字体度量
internal/workbook          格式适配、源值/布局、索引、缓存与查询
internal/sheetsql          工作表及在线浏览共用的单表 SQL 语法和分页边界
internal/onlinedb          数据库协议、只读目录、逐行类型转换
internal/archives          容器目录、按需提取、完整性及缓存固定
internal/analysis          精确十进制、透视、独立分析工作区
internal/calculator        有类型的公式语义与运算
internal/recovery          有界、校验及持久化确认的页面恢复日志
internal/checkpoint        独立任务的来源/规则绑定、完整块及确认游标；F21基础
internal/editdoc           有类型稀疏变更、编辑修订、持久撤销与重试收据
internal/editfile          编辑源全量预检、按源坐标读值及验证新副本
internal/opc               ZIP 部件的原压缩复制、流式替换和完整性核验
internal/separated        保留格内换行的分隔文本转义及文字保护
internal/reconcile         双来源精确核对、重复组与完整明细
                           显式关联完整预检、保留行序及有界配对提取
internal/recipe            声明式分析步骤、字段绑定与匹配规则
internal/export            公共流式导出与 XLSX 快照
internal/printing          来源绑定的纸张/缩放/重复标题及有界物理分页
internal/clustering        显式Unicode候选键、有界排序及原文分组
internal/composition       只读多来源字段对齐、流式追加及源格追溯
internal/fileidentity       文件修订、内容指纹及可靠版本的摘要缓存
internal/localstore         数据位置、流式明密文备份、事务暂存与重放
internal/browserlease       单页租约、刷新代次、在途请求和回收期限
internal/transferjobs       传输准入、取消与提交仲裁、历史与确认重建
internal/savedconfig        带摘要的本地 JSON 设置、读写与替换
internal/searchservice      跨表搜索调度、源行扫描次序与检查点续做
internal/searchtext         源表、筛选与结果共用的小写文本匹配；只处理字符串和借用字节，不解释单元格
internal/searchresults      磁盘命中记录、有界分页、筛选与流式 CSV
internal/taskmanager       进程内并发槽位准入、原子引用计数快照租约、资源固定集、字节预算与已退出任务历史淘汰
internal/server            HTTP、会话、任务及业务装配
internal/ui                TypeScript 前端源码（src/）、确定性打包产物（web/dist/）及嵌入 HTML/CSS/SVG 与格式配置注入
internal/tray, shellmenu    Windows 用户入口
internal/buildinfo         唯一应用版本
tools/frontend             前端 TypeScript 构建、分层 DAG 校验与单元测试入口
tools/project              统一检查、格式化及生成命令
tools/qa                   专项回归、可选性能和私有样本检查
```

## 允许的内部依赖

| 包 | 可以依赖 |
| --- | --- |
| fileidentity / filelock / browserlease / formats / i18n / buildinfo / valueconv / branding / instance / recovery | 不依赖其他项目包 |
| searchdsl | searchtext、excelformula。行查询和单值表达式共用语法。每张表单独绑定列号。长 IN 列表的文本比较复用 Unicode 简单折叠，保留精确数值和日期比较。单值不解析其他列、公式或工作表。 |
| querycache | formats |
| sourceview | formats |
| checkpoint | formats、filelock |
| editdoc | checkpoint、formats |
| editfile | zipread、workbook、editdoc、formats、separated、calculator、opc |
| opc | Go 标准库 |
| zipread | 标准库 archive/zip 及已固定的 klauspost/compress/flate，负责独立 ZIP reader 的有界缓冲解压 |
| separated | 不依赖其他项目包 |
| analysis | valueconv、sourceview、formats（统一文本映射容量） |
| conditional | formats、excelformula |
| excelformula | 无内部依赖 |
| rowindex | formats、sourceview、excelformula |
| styles | formats、excelformula |
| taskmanager | Go 标准库（无内部依赖） |
| workbook | querycache、zipread、conditional、excelformula、rowindex、styles、fileidentity、formats、localstore（快照暂存租约）、searchdsl、sourceview、searchresults、searchtext |
| sheetsql | Go 标准库 |
| onlinedb | formats、i18n、sheetsql |
| savedconfig | Go 标准库 |
| transferjobs | localstore、savedconfig、i18n |
| searchresults | formats、separated、searchtext |
| searchtext | Go 标准库。子串、等于和前后缀遵循 `strings.ToLower`；多选集合的 `SimpleFold`、公式引用和来源类型规则仍由调用方负责。 |
| searchservice | workbook、checkpoint、formats、searchresults |
| archives | formats、workbook |
| calculator | excelformula、analysis、valueconv、formats（统一地址容量） |
| reconcile | analysis、workbook、formats |
| recipe | analysis、sourceview |
| export | workbook、formats（统一快照样式容量）、separated |
| printing | workbook、formats（源打印快照及统一分页容量） |
| clustering | workbook、formats（公共投影排序及统一候选容量） |
| composition | workbook、sourceview、formats（只读联合来源及逐格追溯，不拥有源生命周期或持久化） |
| ui | formats、buildinfo、i18n |
| shellmenu | formats、i18n |
| tray | branding、formats、workbook、buildinfo、i18n |
| localstore | filelock、formats、i18n |
| server | querycache、fileidentity、localstore、browserlease、transferjobs、savedconfig、searchservice、searchresults、searchtext、searchdsl、taskmanager、格式、数据、声明式来源、归档、分析、公式、导出、转换、checkpoint、editdoc、editfile、i18n 和 UI；不反向依赖 tray/shellmenu |

### 搜索和查询回放的缓冲区归属

工作簿的读取、筛选、去重与外部行搜索共用 `external_framing.go` 对 ELNROW03 的字段边界判断。只取一列或排除一整行时仍验证后续字段。并行搜索共享只读计划，每个工作单元独立持有行缓冲和最近一个短命中值。`searchresults` 的遍历、翻页与 CSV 使用同一分帧读取器，按次复用跨工作表片段的缓冲，借用字段仅在当前记录有效；交给调用方的字符串可保留。不匹配的记录仍需解析，异常或旧布局回退标准 JSON 解码。

在线 SQL 固化写入和生命周期由 `database_query_capture.go` 管理，`database_query_replay.go` 只接受完整索引页，统一检查范围、CRC32C、批次进度和结束位置。`database_query_capture_reader.go` 处理 ELCAP001 编码和内存预算。分页与分析可保有返回值，XLSX 流式回调不得保留借用切片。源行、搜索命中与固化文件的编码均未改变。

### 备份、来源与任务

后台任务运行时由任务登记及源引用保护。已离开的工作页可把完成的五类结果、筛选行序和来源引用交给 `server/background_results.go`，其余页面资源随页回收。用户接回结果时建立新的工作页。进程内按任务记录保留窗口和取消状态，迁入会在排他阶段核对打开的工作簿与未结束的任务。

`localstore/space.go` 负责按物理卷合并数据、元数据及加密开销。选定目录的未完成备份带有归属标记，`filelock` 复用系统级独占写锁。恢复准备与日志发布分别位于 `restore.go` 和 `restore_journal.go`。传输管理器在同一把任务锁内仲裁取消与提交。启动仅查看恢复日志的文件元数据，监听启动后重放事务。独立恢复页可以在数据尚未就绪时查询进度。

`localstore` 在配置目录记录事务决定，每个数据卷独立暂存。全部源文件验证后落盘提交计划，每迁入一个单元同步确认游标。重启按计划核对已发布文件并继续。加密格式固定使用 Argon2id v19（64 MiB、3 次、1 通道、16 字节随机盐），按备份内逻辑路径由 HMAC-SHA-256 分别派生对象名和密钥，使用固定为 DARE 2.0、AES-256-GCM 的 minio/sio v0.5.1。每个对象含认证格式字节，空文件也接受完整性校验。依赖和许可随源码发布。

`server/storage_jobs.go` 将 HTTP 请求交给 `transferjobs`。该包保留最近 32 次传输，通过 `savedconfig` 核验和替换收据。遇到损坏时保留原字节，显式重建前再次核对摘要。`source_location.go` 用独立记录绑定经用户核验的新路径，`task_portability.go` 在显式备份时为能核对的旧索引建立内容证明。`fileidentity` 复用可靠的文件修订和完整摘要；无可靠修订时重新读取内容。浏览器请求和上传由 `transport.js` 装配令牌与会话。后台结果使用原任务注册表，已提交任务在执行期间持有独立租约，完成后保留 15 分钟供离开的页面接回。

### 服务入口和前端组件

Go 服务渲染页面语言，Windows 托盘共用本地语言偏好。应用文案和具名参数由[消息目录](localization.md)维护。源值、公式、名称和地址由各自的数据模型提供。

浏览器每 30 秒续租。关闭通知带当前文档代次所绑定的标识，服务端保留 45 秒供刷新接管；未收到关闭通知的会话在连续 10 分钟无活动后到期。服务每 10 秒回收一次，在途请求持有会话至结束。网格背景的窗格裁切和遮罩绘制由 `grid-backdrop.js` 接收可见尺寸，滚动仅更新显示。

网格正文和冻结窗格通过 `multiselection.js` 判定单元格是否在选区内。`range-frame.js` 按当前缩放、滚动位置、冻结边界和可用视口绘制外框。一个连续区域最多生成四段轮廓，冻结分界线和屏外裁切处只绘制实际可见的选区边。选择端点、框选底色和显示角标都留在视图层，工作簿的单元格格式仍由格式适配器提供。

`grid-borders.ts` 先裁决相邻单元格的共享边，再按顶点四向边线决定交点如何衔接。网格、行头、冻结窗格、快速滚动绘制和分页预览复用交点规则。冻结视口读取相邻边界的样式，分隔线单独绘制，窗格裁剪沿用原有单元格尺寸。

原生文件打开入口先分配独立会话，该会话的首次 API 调用再读取文件。网页等待任务由当前文档的 `activity.js` 持有。一次任务可以连续跨过传输、解析、索引和显示阶段，轮询、取消和迟到响应均使用原任务句柄。已有进度区可接入同一指示器，空闲文档不订阅其他页的任务。`motion.css` 负责控件与弹层的时序，网格坐标和大小直接更新。

工作表索引与窗口读取在 `server/sheet_http.go`，后台条件统计索引与跨工作簿容量预算在 `server/conditional_stats.go`，筛选和搜索各有自己的 HTTP 入口与任务生命周期。普通行索引完成即释放网格交互；需要整表磁盘统计的条件规则由独立的后台条件统计任务（`/api/conditional-stats/{start,status,cancel}`）在共享后台索引槽内构建或修复，前台视口读取保持只读非阻塞并将未完成规则如实标为计算中，后台完成后自动刷新当前视口，关闭原格式时推迟或取消统计。`internal/conditional` 按成本自动选择短范围视口缓存、中短滑动窗口增量求和、共享定界聚合或磁盘前缀/分组/匹配索引，磁盘索引存放于本地数据 `conditional-stats` 独立可重建缓存分组，不纳入备份，并在全局可配置上限内按 LRU 淘汰闲置文件、保护在用读取器及已打开工作簿。快速跨表搜索由 searchservice 限制在两个在途工作表内，全量查询沿源表顺序流式生成结果。searchresults 通过 workbook 的临时文件配额分配磁盘，查询完成后支持只读分页与导出。关闭结果会等待已开始的读取。分析工作区、源字段、查询任务、结果导出分别在 `analysis_workspace.go`、`analysis_source.go`、`analysis_query_job.go` 和 `analysis_results_http.go`。按区域扩展的分析列和普通分析列共用字段命名，稳定的字段 ID 绑定源列号。

`workbook/xlsb*.go` 以 MS-XLSB 规范解码 OPC 工作簿内的 BIFF12。表内数据顺序写入 `ELNROW02`，富文本、共享公式状态、数组锚点及行样式使用 XLSB 独立缓存域。全量共享字符串以磁盘偏移读取，前缀预览单独限读所需字符串。工作表边扫边保存布局及规则记录，同一张表的构建受公共索引门控，异表可并行构建并复用已确认的共享字符串缓存。XLSB 缓存域为 `xlsb-biff12-v3`，早期开发缓存可随未使用缓存清理。

`onlinedb` 负责专用驱动、TLS、目录绑定、字段定义、引擎标识符及源值转换。`server/database.go` 管理本机页面任务和取消。所选表顺序写入 `ELNROW02` 行文件和原生磁盘索引，边写边计算两个 SHA-256。v2 清单包含无凭据的来源标识、每表时间、字段、记录数和查询口径。清单摘要给完整快照目录命名，目录随即原子发布到本地数据的 `database-snapshots` 分组。该分组进入现有流式备份与恢复。采集和删除暂存使用与备份相同的所有权标记和进程锁机制，单列统计占用。启动时只回收可证实的遗留暂存。新旧快照都把原始行与索引保存在清单旁边，搜索与查询结果使用 `CacheRoot()` 下单独派生的工作簿缓存键。打开、单独核验、采集记录导出和显式来源绑定校验摘要。网格按清单及当前表部件检查修订，修订变化时重验对应文件。删除确认在本机请求与数据管理排他区内重新核对已登记成果和来源租约，原子移出目录后释放空间。旧版依然可离线读，保存副本时标出摘要和来源元数据的边界。

界面的 A1 坐标转换由 `cell-address.js` 提供，调用方传入来源容量。命令检索、键盘选择及可用性判断由 `command-palette.js` 管理，操作回调由应用装配。视口的覆盖范围、字节估计和缓存淘汰由 `viewport-cache.js` 管理。网格请求直接持有写入或复用的条目，缓存总量由同一组件维护。

复制沿用当前工作表的源合并索引，无需读取虚拟网格的 DOM。普通视图将矩形扩到完整的合并范围后计算容量。编辑副本网格按本次修订投影选区内的值和公式结果。HTML 表格在左上角写入 `rowspan` 和 `colspan`，TSV 在覆盖坐标写入空字段。行序发生变化时，只对按源顺序相邻的对应行写入跨行合并。Windows 由浏览器将 HTML 片段写成系统剪贴板格式。原生回归从该剪贴板执行普通粘贴，逐格读取 `Value2` 和 `MergeArea`，并检查矩形外围。[HTML 表格模型](https://html.spec.whatwg.org/multipage/tables.html#table-model) · [Windows HTML Clipboard Format](https://learn.microsoft.com/en-us/windows/win32/dataxchg/html-clipboard-format) · [Excel Range.MergeArea](https://learn.microsoft.com/en-us/office/vba/api/excel.range.mergearea)

### 从一次格内编辑到一个可下载的副本

1. `server/edits.go` 负责 HTTP 路由、请求解码和错误映射。`edit_session.go` 持有底稿绑定、租约和恢复，`edit_cells.go` 将读格、候选选项和提交接入当前修订。`editdoc` 确认一批变更并维护撤销和重做。
2. `workbook` 将标准数据验证和 Office 扩展验证解码为同一个源规则，解析工作表名称和绝对区域。`editfile` 按目标坐标取出规则，使用底稿、当前修订和整批拟议输入核对下拉来源。工作表保护、合并、数组和透视结果各自提供覆盖区域。
3. `editfile/xlsx_parts.go` 登记部件路径、内容类型和关系。`xlsx_styles.go` 读取实际单元格样式索引及锁定状态。`xlsx_tables.go` 沿工作表关系绑定表格范围和字段，`table_edits.go` 将用户输入展开为经过保护和数据规则检查的单一事务。普通表可完整扫描，大型表通过 `xlsx_window.go` 将目标和共享公式锚点映回源部件的字节偏移。
4. 两种扫描路径都将按源偏移计算的修改交给 `xlsx_parts_write.go`。`opc` 按部件流式复制或替换，重读输出核对条目、CRC 和 SHA-256。`editfile` 随后重读坐标核对实际值和类型，`Outputs` 发布通过核对的副本和修订收据。

生产包与 `cmd/excellens`、`cmd/perfprobe` 的导入边界由 `tools/project/architecture.go` 检查。生产代码只能导入登记的仓内包，`opc` 的依赖必须来自 Go 标准库。添加部件时，在 `xlsx_parts.go` 登记识别与关系约束，在对应语义模块处理它对可编辑区域和重算的影响。

#### 修订、底稿与生成件

`editdoc` 在 `edit-documents` 中记录单元格值、样式、矩形规则和计算列模板的前后状态，复用 `checkpoint` 的系统租约、块摘要和确认记录。新建文档采用编辑语义 7，版本 1～6 的已确认记录可重放。旧布局按绑定底稿重新识别可写坐标。操作按修订提交，重试可取回已有结果。底稿从只读句柄按 SHA-256 绑定，独立生成件和收据保存在 `edit-files` 中。打开生成件会走公共工作簿读取入口。

整行列、表名和透视图表操作共用 `server/edit_structure.go` 的文档租约。`editfile` 先合并当前修订，再按 OPC 关系重写有关部件，核验后以修订号保存到 `edit-revisions`。日志记录新底稿的身份、摘要及布局，撤销时切回前一底稿及其稀疏输入。服务重启后从同一份日志恢复。`edit-tools.js` 负责工具选择和表单，网格、生成与恢复沿用同一个编辑控制器。

透视字段布局和分页选择由 `editdoc.PivotAxes` 表示，原始类型随选项保留。`editfile/pivot_schema.go` 匹配当前源标题和缓存字段，`pivot_items.go` 管理字段项的序号、顺序及筛选，`pivot_axis.go` 聚合两轴祖先的交叉点。`pivot_matrix.go` 决定单元格结果，`pivot_layout.go` 将对应的轴定义写入同一副本。浏览器的 `edit-pivot.js` 只在打开筛选时读取绑定到当前修订的候选，网络响应不会覆盖新布局。服务端从同一个修订快照取得源索引、输入覆盖和公式结果。分页游标最多保留该修订最近使用的一列，读取到下一页的首个项目即停。搜索复用已读的带类型项目，修订或字段变化时更换游标。中文排序使用 go.mod 固定的 golang.org/x/text。

`EditBatch` 将底稿、当前修订和本批拟变更合并校验，下拉候选按来源坐标排序，因此同批新增选项与选用该值可以一次提交。`/api/edits/choices` 按需返回当前修订的文本选项。剪贴板版本 1 可接收文字，版本 2 可携带类型及样式。样式、格式与规则的预览签名绑定进程和对应修订。

修订内计算由 `calculator` 解析公式，`editfile` 维护依赖和结果。普通报表按依赖传播缓存失效。公式结构变化时移除旧计算链及其关系与内容类型声明。大型台账的按坐标写出路径保留宿主公式和计算设置，发生编辑时标记 Excel 重算，需要在重算后刷新的透视缓存单独记入生成收据。数据规则和既有验证信息保留在各自的工作表。 [计算过程及边界](xlsx-grid-editing.md)

F21的`server/search_checkpoint.go`将既有普通/公式/引用/高级搜索接入独立`task-checkpoints`目录，来源路径/内容/解析及规则版本与精确索引/行缓存签名分开绑定。全簿按源表顺序确认阶段，每4096条完整记录保存小游标，仅新增命中进入完整块；`workbook/search_resume.go`在保留命中前计入独立恢复容量，普通搜索不套用该容量。`task_checkpoint.go`只列有界元数据，恢复要求预期修订与相同来源；丢弃在OS租约和目录锁内原子核对修订。任务沿用共享查询/索引槽和源固定/取消/关闭生命周期，目录准入仅对未改变持久状态的锁忙做可取消短重试，不重试不确定写入。可靠文件修订直接绑定缓存，不具备可靠修订时流式SHA256回退；来源及缓存变化拒绝恢复，不隐式重扫。查询、六格式公共导出及紧凑恢复界面均已接通；实际验证边界见[恢复记录](task-recovery.md)。

F21筛选/排序由`workbook/filter_scan.go`共享原编译条件、列缓存和比较器，`filter_resume.go`发出完整记录源位置并从完整筛选行序重建排序；恢复后半段不能发布缺前缀列缓存。`server/filter_checkpoint.go`/`filter_checkpoint_order.go`将32位位置流接入相同持久目录，先完成私有、唯一/范围/表头及成员验证，再经公共`RowOrder`发布；排序重建必须核对已确认的输出前缀。`checkpoint.VisitCandidate`边读边验完整摘要/链，只允许私有候选，不改变原`Visit`的先验契约。来源/租约和短重试由`task_checkpoint_source.go`及`checkpoint_retry.go`复用，搜索封套不变；筛选状态先取独立快照再写HTTP，避免慢客户端占任务锁。界面恢复沿用原网格/可见行提交；已确认的完整条件数组供高级筛选后多级/表头排序共用，保留同列多条件，不以单条件表头Map替代原查询。

F21导出输入由`server/export_selection.go`共用原范围装配，`export_checkpoint.go`持有来源/精确索引、输出选项、隐式物理范围及显式源行摘要；不持久化filter/view/job ID。`workbook.SourceRowSnapshot`用内部坐标序列复用有界行序存储、唯一性/映射/配额和引用，不暴露成物理记录的`RowOrder`；源行引用计算复用普通读取的迭代器。`export_checkpoint_rows.go`以同步迭代器在单次`VisitCandidate`中跨块重建私有快照，全部摘要/形状/来源验证后交还输入拥有者。`capture`中断明确要求重选，`ready`只确认输入，不能当作输出完成。普通导出仍不创建持久任务；显式recoverable路径已接六格式驱动与公开任务/恢复/下载，整项验证边界见恢复记录。

`tools/project` 用 Go AST 检查全部平台生产源码的导入，不受当前 GOOS 构建标签影响。测试可装配多层。新增包或跨层依赖必须同时说明职责并更新规则；禁止用空接口或通用 util 包绕过职责边界。

F18的`reconcile/relation.go`复用原有源类型/显式文本或精确数值键和`workbook.SortKeyStream`；公共`BuildRowOrder`向已有有界行序构建器流式提交位置，共用逆序、校验、映射引用和临时磁盘配额，源缓存编码不变。预检只归并键组起点及计数，输出数量用int64并以字符串编码。`relation_order.go`在每组内按原序保留七模式各前100个紧凑候选，不能进入全局前100条时跳过剩余组合；预览直接读取固定位置，不再次归并整表。完整提取先核对上限，再经共享有界排序恢复左表原序及同左记录的右表原序；仅右侧模式按右表原序。配对元数据固定45字节，不复制源值，双读取器复用连续相同位置，不缓存整组；状态/来源/匹配数量不一致的记录拒绝。完整CSV按字段列输出原值，附对齐的类型/存在/缺缓存/源列数组；来源固定、检查及原子发布归server。`server/relation_source.go`复用`buildTypedTableSource`，单独的64列容量不放宽旧对账限额；原生文件及分析表内容版本在每次操作前后核对。来源/内核/CSV与任务和界面的实施边界见[关联记录](table-relations.md)。

F18通过`internal/taskmanager.Lease`统一输入、完成来源及编码响应的独立引用（原`server/source_lease.go`与`composition`/`analysis`/`row_view`四处重复CAS租约已合并），最后释放清空载荷，不能用关闭句柄继续保留未计费正文。`relation_snapshot.go`排队前固定双来源，准备另借输入；`Source.RetainedBytes`记录分析表选定投影费用，公共`RowOrder.RetainedHeapBytes`与`Relation.RetainedOrderHeapBytes`区分驻留数组和磁盘映射页，快照Go堆计费经`taskmanager.ByteBudget`跨标签共享，不宣称是总RSS上限。`relation_tasks.go`按完成预检派生七模式任务，状态轮询不重复传正文；候选完整成功后发布，旧结果保留，清除/切档/关停只摘取自己拥有的引用并锁外回收。结果GET另借编码字节，写网络前归还查询槽和缓存锁。字段读取共用F17异步字段任务及源签名，`relation_export.go`复用公共导出中心和原子发布；`relation_navigation.go`验证两侧真实原格后接公共导航。当前后端与界面的验证边界分开记录，不增加源写回、缓存编码或运行依赖。

F17/F18的字段选择统一由`field-picker.js/css`负责单选、多选、搜索、有限分页和迟到按钮隔离；原始表头对应使用一次摘要索引，只建议完整唯一的表头。`composition-tasks.js`的`ExcelLensSourceTasks`复用来源身份、轻量轮询和独立令牌回收，可接入不同业务端点。`relations-model.js`在DOM外核对精确整数、完整查询/来源、七模式形状、原值状态、原序及响应容量，`relations.js`只在完整候选和视图均成功后替换旧结果。列数按实际容器宽度分页，尺寸和主题变化只重绘现有结果；全量CSV仍经公共导出中心，切档与迟到导航各自清理拥有的资源。

`server/persistence.go`按持久化文件路径提供读写锁，标记及分析工作区的读改写跨浏览器会话串行化；先取得App自身的锁，再取得文件锁。选区的源行映射由`server/selection_rows.go`拥有，复制、即时统计及选区导出共同调用；前端保留端点与可视行号配对。TSV编解码和粘贴边界验证统一在`ui/web/clipboard.js`，解析及验证全部成功后才创建编辑请求。

F10的`clipboard-special.js`将公共读取的CellData转为TSV/Markdown/版本1 JSON，并生成独立编辑表的文字变更计划。`clipboard-panels.js`负责读取、取消、迟到请求处理、有限预览和显式保存。复制行列、格数和字节预算由`formats`统一注入。`/api/range`可在同一来源的有界读取中附带一个源表头行，表头计入容量。开始及发布前核对工作簿、工作表、选区、筛选及可见视图。独立编辑表粘贴沿用草稿、修订号与一次`ApplyEdits`。编辑副本的有类型值、公式和普通样式走单独的修订绑定接口。

`server/saved_config.go`拥有供命名视图、分析方案、行显隐及分析显示偏好使用的用户配置封套，提供有界读取、严格结构、版本/校验和、Sync及保留旧文件的替换。命名视图从成功的`FilterResult.Spec`捕获规则，按源内容和字段签名验证后重新使用公共筛选链路；查询失败不覆盖当前网格，不持久化整表或临时行序。配置路径不参与缓存维护，跨页面保存需预期修订号；详见[实现与验证](named-views.md)。`server/analysis_display.go`单独维护跨工作簿的显示偏好；`ui/web/analysis-numbers.js`仅格式化聚合单元格，以十进制文本/BigInt处理千分位及科学计数法，保留原始Cell与精确提示，不参与源值解释、查询身份或导出。

F17的`server/composition_store.go`复用该封套保存版本1联合定义，不复制正文。`analysis_composition.go`将已准备联合来源接入公共`analysisSourceSnapshot`拥有者、字段/画像/聚合/层级/明细/异常链路；按输入工作簿格式判断数值资格，真实源行与联合序号分开。`analysis/provenance.go`只描述不可变追溯信息及明细列，不依赖workbook或composition读取层；联合Query携完整定义，报表升级工作区版本6，旧1～5兼容且不降级。独立扫描先取共享查询槽再取缓存读锁，过滤恢复复用已持槽；目录/根结果清除不提前回收其他消费者，源值/索引/布局缓存不变。`composition-model/tasks.js`及`composition.js`接入有界字段对齐和迟到清理，`analytics.js`在字段获取成功后原子替换来源；导航从完成任务核对真实来源/原列。单表分析方案继续明确拒绝联合重放，详见[多表追加](table-composition.md)。

`workbook/catalogue*`拥有F12的有界名称/表对象元数据和纯元数据引用解析；`ReadCatalogue(ctx)`不扫描工作表正文或建立索引。OOXML关系中的表部件先保留为未确认候选；`ConfirmCatalogue`绑定同一来源/Sheet/索引并确认真实声明。普通索引复用已有标签扫描捕获小块，完整CRC成功后生成独立版本1证明。BIFF名称在既有Globals扫描中捕获，别名保留原Lbl编号；表对象在首次行扫描中捕获Feature11/12及FRT续记录，不按源值或显示名称猜测定义。两类证明共用4MiB/32表LRU和共享加载所有权；旧证明仅在显式确认时重建，OOXML核对缓存XML与源CRC，BIFF只扫描所选子流、不重读SST或解码单元格。已准备的暖索引可直接复用绑定来源/Sheet/大小/CRC/校验和的小证明，目录读取不因证明损坏而暗中重扫。公开表定义不暴露共享缓存的可变指针。`xls_sheet.go`统一处理工作表/嵌套图表BOF/EOF，修复父表提前结束；BIFF行缓存改用`-biff2`路径按需重建，XLIDX009、ELNROW02、SourceLayout v6及其他格式缓存不变。

`server/catalogue.go`提供来源绑定的异步读取/显式确认、状态、取消、清除、分页、详情和定位；排队前固定Workbook与已有索引，共用跨页面查询槽位，完成快照不可变并受独立历史/编码字节预算约束。切档和关闭在App锁内取出旧任务、锁外等待退出，不能误清新来源任务。上传和压缩包打开直接返回内容及路径身份。`ui/web/catalogue.js`复用`analysis-jobs.js`和公共源坐标导航，独立校验列表/详情/来源/导航请求意图；新目录首屏成功后才替换旧目录，迟到拥有者会释放。界面入口、定义保留及验证边界见[实施记录](catalogue.md)。

`workbook/data_rules*`拥有F15的按需源规则读取和不可变元数据，不在普通打开、索引或滚动时扫描规则。OOXML显式遍历所选Sheet缓存标签并核对源部件CRC，x14沿真实扩展路径、URI及嵌套命名空间读取；BIFF8沿用公共工作表子流读取器核对DVal/Dv/CONTINUE，分段字符读取严格验证UTF-16，不解码单元格。原XML/属性、独立容器及BIFF物理记录/逻辑公式令牌保留，复杂条件不执行。公共BIFF公式解释修正Ref/Area坐标与RefN/AreaN偏移，受统一文字/工作预算约束；BIFF行缓存从biff2升为biff3，旧缓存按需重建，XLIDX009、ELNROW02和SourceLayout v6编码不变。`source_range_index.go`与条件格式共用压缩区域树，`List`只输出摘要，`Detail`分别分页源范围和候选项，`Area`只取单个矩形；未知范围与未完整读取不能伪装为没有规则。缓存独立限额并提供共享取消/等待者重试，公开结果深拷贝。

`server/source_metadata_tasks.go`与名称目录共用泛型任务、查询槽位、来源固定、取消/迟到清理及有界历史；`server/data_rules.go`另绑定已经准备的精确索引和来源/路径/Sheet，保留最多2份且合计保守预算64MiB的规则快照。界面复用任务控制器和公共源坐标导航，当前格/全表、类型/状态、原始定义与分页文字列表均按需读取，不自动执行验证公式。读取失败不发布空目录，刷新候选首屏失败不替换旧结果，翻页和详情响应有独立意图守卫。底层与本次接入验证分别记录，见[实施与验证](data-rules.md)。

`workbook/print_settings*`拥有F22的统一只读源打印设置、作用域名称、原始XML/BIFF物理记录、分页边界及未知状态。`SourcePrintSettings`只接受同一Workbook已经准备的精确索引；打开、索引和滚动均不调用。OOXML复用缓存XML并核对源ZIP大小/CRC；BIFF8只扫描所选工作表子流，排除嵌入图表及自定义视图，`fNoPls`未定义字段不取占位值。打印机配置及页眉图形只保留证据，不联系打印机或外部关系。`sheet_metadata_cache.go`为规则和打印设置共用单次加载、等待者取消重试、LRU及发布前来源校验，IO/回调不持锁；公开打印快照深拷贝。`biff_unicode_text.go`为规则和打印文字共用有界跨记录Unicode解码，调用方分别设置容量。已有值/行/布局缓存版本不变；打印几何不使用限幅后的网格尺寸，分页及预览接入状态见[实施记录](printing.md)。

`workbook/print_geometry*`另存源打印行列尺寸和属性，复用上述XML结构扫描/源CRC及元数据加载所有权，不复用显示布局的限幅或100,000段上限。相同属性复用字典项，轴区间保持源坐标，列区间按源顺序覆盖；默认尺寸、源隐藏、零尺寸和未解释状态分开。物理长度以整数纳磅累计，128位前缀避免巨大前缀后的差值丢失及局部溢出，范围查询为二分查找；缺少可见尺寸或请求长度超容量时明确拒绝。列宽按Normal字体换算时标为近似，源原文保留，JSON中的整数长度编码为字符串。缓存最多4表/128MiB，单索引96MiB，源列覆盖工作预算及长度量化由formats维护；只有显式`SourcePrintGeometry`才读取，不改变现有缓存编码或运行依赖。

`workbook/print_source.go`联合固定同一Workbook/Sheet/精确索引的打印设置和几何，身份包含内容及路径；创建、分页发布及取页时拒绝来源变化。`print_geometry_view.go`只覆盖真正缺失的默认尺寸，保留原始状态与派生标记，通过前缀中的缺省位置计数共享百万段几何，不复制行列数组或修复坏源值。`printing`只消费此绑定快照，负责物理单位、纸张/边距、来源及预览覆盖、重复标题、Office兼容手工分页和有界按页源切片。适配页数反算可用容量，不使用金额或浮点累计；超大单行列分为连续物理切片，隐藏间隔不展开，结果失败不发布部分页。页数、片段、字节及工作量限额由formats维护；任务槽位、源固定及界面仍归server/ui，本包不控制打印机、不写源文件。

`server/printing_tasks.go`复用泛型元数据任务、公共查询槽位和来源固定，保留有界打印计划/源属性/公共合并快照，预算包括计划绑定的源几何及设置。`printing_page.go`在同一来源引用与缓存读锁下按页消费整数几何，使用公共源行读取获得原CellData、富文本/条件呈现及引用样式。完整源矩形与实际页面切片分开，合并锚点及隐藏起点不搬移，巨量隐藏间隔用前缀跳过；单页格数/字节/轴项和工作量由formats维护。创建时以完整OOXML打印扫描的合并声明核对公共SourceLayout；数量、命名空间、容量或重叠未知时明确拒绝，源缓存编码不变。清除及历史淘汰取消已完成任务的上下文，取页同时绑定HTTP与任务取消，排队期间也能立即释放来源；发布前再次核对任务/来源/索引。只读预览界面已接入，按页读取、缩放和只读覆盖的契约与验证边界见[打印实施记录](printing.md)。

第二阶段开发树的`rowindex.RowOrder`（`workbook`以类型别名沿用）持有不可变的源索引位置顺序，`RowSet`提供同一数据的源序成员视图。连续区间只存起点和数量，小结果保存uint32，大结果用`ELORD001`私有临时文件校验后映射；反向定位由有界uint64排序段、最多16路归并建立。进程重启不复用中断结果；行序不改写源行缓存。第三阶段的原生已用区域规则升级单独处理源索引版本，见下文。

`rowindex/sort_order.go`和`sort_run.go`完成比较键分段排序。驻留数组、字符串分配余量及双缓冲归并头计入64MiB工作预算，短文本复制自身字节，避免保留大源字符串。小结果内存快路径与`ELSORT01`排序段共用精确比较器、五级键和源位置并列规则；自然顺序是显式文本模式。归并按比较键实际最大长度进一步收紧最多16路扇入，头/长度/CRC/源位置/段内顺序校验全部通过后才发布结果。排序阶段保留单独进度，取消或失败不会替换旧视图；详见[实现与验证](row-order-and-sort.md)。

`server/filter_result.go`在结果表锁内取得独立行序引用。请求和导出结束时释放自己的引用；淘汰、清除及切档释放结果表引用，最后一个引用才解除映射、删除私有文件并退还空间。finalizer仅兜底，不依赖GC及时性控制磁盘预算。完整筛选导出直接持有该顺序，视口只复制有限页；明确包含空白冻结行的选区目前仍使用已有有界源行号数组。

临时查询文件统一由`rowindex/query_file.go`登记：共享8GiB和8192文件预算只由formats定义；登记/创建与中断文件清理使用同一锁，避免Unix上活跃文件被误删。文件名携带进程归属，其他活跃进程已经关闭句柄的排序段也受保护；无法确定进程状态时保留文件，PID复用时可能保守延迟回收。删除失败仍计费并重试，当前及历史缓存清理保护在用查询文件。`selectionRowView`共同处理冻结位置、可视页和源格定位，手工源范围通过成员秩取子集，避免扫描全部显示顺序；计算选区按实际可视位置访问。

`indexedStream`共享正向/反向预读：相邻递减源偏移向后取1MiB窗口，分散跳转采用16KiB对齐小窗，防止倒序导出为每条短记录重复读取1MiB。窗口仍按已校验的源偏移切片，XML严格回退和外部二进制解码语义不变。

`workbook.SortKeyStream`为对账投影复用排序段及预算；`reconcile`用源类型和长度编码复合主键，两侧迭代归并且不展开重复键的多对多组合。`server/source_pins.go`与共享缓存锁保护跨标签来源、附件、上传和排队导出，结果清除不提前回收其他使用者。样例有界、完整CSV沿同一快照重跑并核对全量计数。实时定位另核对来源身份，失效时拒绝跳转；详见[对账实现与验证](reconciliation.md)。

纵向导航复用工作簿单句柄流式扫描，以连续占用区间缓存并二分查找边界，缓存按切片容量计入64MiB总预算，最多16列；扫描复用共享查询限流，取消与切档不发布过期结果。列缓存从字典转为完整字符串数组前，先核算展开后的预算；无法缓存时继续原始扫描。

详细分析及定位检查也复用`selection_rows.go`：用户捕获的可视选区保留端点配对、冻结行和筛选顺序，手输地址保持源坐标语义。定位检查通过显式行序列处理稀疏选区，不扫描两端之间未选中的行；查重使用不展开指数的精确十进制键，并保留源类型区别。即时统计、详细分析复用`VisitRowsContext`及共享查询槽位；导出使用跨会话共享的两个槽位，在占用缓存锁或建立索引前排队。

分析行追加在工作区文件锁和预期版本校验内计算真实行数，不用空值写入模拟扩容。浏览器`analysis-drafts.js`保存未确认的单元格与粘贴草稿，旧确认不能清除新草稿；重读服务快照时叠加草稿供核对。写入携带工作簿身份，队列内取得最新版本。`recovery.js`串行合并增量，在配置目录的独立日志得到Sync确认后清除相应待确认项；恢复草稿只叠加，不自动提交分析工作区。

`recovery`包不解释公式或业务类型。`server/recovery.go`按用途验证输入，根App的所有标签共享同一个Store和独立恢复限流。`ELREC001`帧包含长度、CRC、修订号及请求摘要；重试必须匹配数据和版本。文件名以小写Base32可逆编码页面标识，避免Windows大小写文件系统合并不同标识。未完成尾帧先保留证据，完整帧损坏失败关闭；检查点交换保留备份。单副本8MiB/20,000项、单项64KiB、日志64MiB、最多64个且32MiB计费的内存缓存。该计费不是整个Go进程内存上限。恢复数据不参与缓存清理。

`analysis/aggregate.go`按字段合并指标需求，一条参与记录的同一指标字段在聚合与诊断时共用一次精确解析；各合计分别更新，仅维护需要的状态。`analysis/issues.go`共享转换失败、数值排除和缺缓存范围，聚合只保留前100个、最多512码点的样例；提取和完整流式CSV使用同一诊断访问者。编辑表内容按行流式摘要绑定分析任务，防止相同数字修订号掩盖不同内容；元数据读取不额外计算整表摘要。

F09的`analysis/comparison.go`在原始第一指标精确排序之后、Top-N之前为每个指标生成独立`Cell.comparison`，原`exact/display/count`不变。完整行/列/范围分母来自同一扫描；双向累计合并原累加器状态，平均保留权重、去重合并文字集合，不相加非加性子结果。额外集合/输出计入同一查询工作预算，按需层级只处理当前父范围；取消/超限不发布部分派生页。保存比较查询的工作区使用v4、分析方案使用步骤v3，旧版拒绝而非静默丢弃。公共结果表保留精确比值及状态，XLSX同时检查15位精度和Excel数值范围，不能落成下溢0。前端比较模型统一标签、范围及原始/派生提示，原数字设置只增加派生值和百分比单位适配；图表采用近似绘图并保留精确提示。详细证据见[占比与累计](analysis-comparisons.md)。

F11的`clustering`包只在显式任务中规范化可信文本并复用`SortKeyStream`分组：分段十六进制键保留规范文字/源类型/原文/源行/公式状态，不以哈希相等代替原文。单次来源扫描、确定排序、完整次数和有限位置样例受独立候选预算保护，失败不发布部分结果。`server/clustering.go`复用泛型元数据任务/查询槽、来源范围独立引用、路径及精确索引；确认限定组内原文，只产生声明式`map_text`列，候选CSV复用公共导出槽和原子发布。`analysis.Value.Textual`仅表示公共读取确认的文字匹配资格，不能改变数值解释或冒充完整源类型；映射按有序表二分且不级联。工作区5/方案4保存新语义，旧版拒绝，源值/索引/布局缓存编码不变。`formats`统一能力及容量，SQLite缺少可靠存储类型时拒绝，不按占位文字猜测。界面失败保留成功结果，取消/迟到/分页/确认/导航分别守卫。实现和验收边界见[疑似重复值聚类](value-clustering.md)。

异常CSV和普通源导出复用`newExportJob`及`publishExportFile`，统一任务数、共享导出槽位、取消、下载票据、临时文件同步与发布。浏览器只接收进度和下载链接，不物化完整异常列表。编辑副本提取另受10,000项、单格4000码点和16MiB文本预算约束，截取明确标注。

`analysis-jobs.js`拥有开始请求、取消、轮询及完成任务，开始响应在取消后返回时继续回收该自有任务；序号和工作簿身份决定是否可发布进度与结果。`analysis-results.js`以工作簿和查询为键保存完整结果快照（结果、查询、任务编号），LRU最多8项，保守估算引用结构和UTF-16文本不超过24MiB；大结果仍可作为当前结果显示，但不加入缓存。缓存预算不代表活动图表、当前结果及整个浏览器的总内存上限。

单格编辑容量由`analysis.ValidCellText`以合法UTF-8及Unicode码点校验，编辑、持久化及备份验证共用；`clipboard.js`保持相同字符语义，并分别验证原始UTF-8文本及JSON编码后的2MiB请求预算。一次粘贴为原子事务，只有用户明确重试的既有独立草稿允许按字节及格数预算分批。原工作区版本1继续读取；首次保存带来源范围的报表时使用版本2，旧应用明确拒绝，防止忽略范围后扩大为整表。载入、保存及备份校验共用版本/范围规则；索引及源值解释不变。

查找范围仅在访问者明确声明`RangeValue.Ordered`时允许正向精确或通配查找提前结束；数组与单列流式范围声明此能力，反向、近似及未声明有序的范围保留完整语义。图表只将精确结果转换为浮点绘图值，分数用有效数字和数量级近似，缺失值、超出浮点范围与真实零分别处理，不改写计算结果。

`sourceview`拥有可保存的筛选/排序、显隐设置和带源/可视端点的范围规则；`workbook`以类型别名沿用既有接口及规范化实现，布局v6和各值缓存编码不变。`server/analysis_source_*`捕获或重建同一来源范围，以独立引用持有源、索引、完整筛选、显隐及流式选区计划。任务、画像、下钻、明细、异常和分析方案读取共用该快照；临时ID不进入保存的查询规则。字段画像复用分析槽位，取消排队不读取数据。界面接入和验证边界见[工作区来源实现记录](analysis-sources.md)。

`sourceview.Append/TableRef`描述有序的只读联合来源及显式列映射；`composition`按列流式追加并分开保存追加序号和真实源格。`server/composition_source.go`绑定公共适配器和独立来源引用，`composition_tasks.go`拥有异步准备、取消/清除/淘汰及切档/退出；释放映射、来源和预算在App锁外执行。工作线程先取得共享查询槽再取得缓存读锁，范围恢复借用已有槽；其他调用仍走原来的限流入口。`composition_budget.go`在根App对排队配置、保留响应和来源快照统一计费，最后借用者关闭后才退还源预算；新格式及源值/索引/布局缓存版本均未改变。当前任务包已验证，分析/持久化及界面接入边界见[多表追加记录](table-composition.md)。

`analysis/tree.go`只查询当前分组层，复用同一十进制、转换和筛选执行路径；`server/analysis_tree.go`以已完成根任务绑定来源，排队前固定独立引用。子任务另设有界历史及结果字节预算，不淘汰根报表；关闭等待任务退出，取消不发布部分结果。`analysis-tree.js`拥有独立分支意图、取消/迟到响应清理、前缀树及有界LRU缓存，渲染按根列键对齐、分页且不创建未展开后代。层级报表使用工作区版本3，层级分析方案使用步骤版本2，旧版本明确拒绝。实际输出范围及验证边界见[层级透视记录](analysis-tree.md)。

## 格式链路

关联导出O01的`reconcile/relation_csv_metadata.go`只缓存有界、完整相等的类型/状态JSON，不保留源值，签名碰撞和容量拒绝均走真实编码。`relation_csv.go`复用自己的记录槽并在每次返回前清空借用文字；来源身份、原列和CSV语义不变。`export/csv_archive.go`为服务器的普通CSV生产器提供单成员标准ZIP流式封装，64KiB间隔检查取消，关闭/写出错误向原子发布层传播；不写未压缩中间文件，也不改既有多表ZIP/断点续写压缩器。格式选项和推荐阈值统一由formats注入，公共导出中心显示实际ZIP格式，旧无format请求仍输出CSV。边界与测量见[优化记录](relation-export-optimization.md)。

任务生命周期O02沿用现有任务与来源模型：状态接口在锁内取得状态和已发布的不可变结果引用，锁外JSON编码/写网络；不为缩短锁而复制整份分析表。导出准入和历史淘汰以`done`确认工作协程及其资源回收，按时间淘汰最旧的已退出任务。对账`closeSources`统一锁内摘取、锁外回收双来源，失败/取消不让历史继续固定来源，成功结果和已排队导出各保留自己的引用。专项与验证边界见[生命周期优化](task-lifecycle-optimization.md)。

O03的`server/query_history.go`在App锁内共享筛选/搜索的退出边界与最旧回收，容量统一由`formats.QueryTaskHistory`维护，普通、磁盘缓存及恢复准入均不得绕过；仍有在途拥有者时限流。被拒绝的新建恢复点只丢弃自身未发布的精确修订，已有恢复被拒绝时保留确认点；释放/丢弃失败不冒充成功。独立行序和结果消费者不随历史回收而改变，源缓存编码不变。验证器仅在测试中使用真实HTTP与进程采样，见[资源基线](stability-baseline.md)。

F24的`analysis/snapshot.go`从完成结果投影一个显式指标，保留原查询/字段/来源及精确状态，以结构化分类键和系列做有界有理数比较，不读取原表。`server/comparison_snapshots.go`只接受完成任务ID与来源身份，从服务端捕获；独立版本1目录复用公共配置封套、路径锁和预期修订，不改变分析工作区或源缓存版本。目录/详情及比较均在网络写入前释放持久锁，比较共享分析槽并在编码完成后归还；取消在逐分类边界检查。`snapshot-model.js`拒绝身份/形状/容量错位，`snapshots.js/css`拥有两侧接受结果与迟到守卫，小趋势复用公共图表数字语义和共同刻度，容器/主题变化只重绘。具体边界与验证见[比较快照](comparison-snapshots.md)。

所有入口从 `formats` 获得扩展名；压缩包解析与文件格式解析各自保留具体解码分支，避免支持名单和真实实现混为一谈。浏览器配置随首页一次注入，不再维护另一份扩展名、源格式容量或样式名单。

适配器输出统一的 `Workbook` / `SheetMeta` / `CellData` / `SourceLayout`。XLSX/XLSM 流式读取 ZIP/XML；BIFF8、HTML、文本和 SQLite 转入已有二进制行缓存。两种缓存共用行读取、查询、视口和导出接口，不为新增显示问题重新实现网格。

源布局v6侧文件另外保留压缩显隐/大纲区间、默认隐藏/零尺寸、显式正尺寸及条件块XML范围/命名空间；旧v2～v5不复用，OOXML从缓存XML标签流迁移，BIFF8重读布局记录，不重建源值索引。布局加载同表合并，IO不持map锁，等待者可取消。`conditional_*`提供DXF差异、二维范围索引和有界精确求值；未知结果不当false。`RowReadOptions.ConditionalFormats`显式接入公共批量/流式读取，派生显示与样式单独存放，源字段不改写；`reader_numbers.go`覆盖真实缺失行，不修改值索引。引用复用同一句柄并计费，普通值读取不启用。主/冻结网格、复制与HTML共用呈现模型；XLSX以源XML保留补丁和有界样式去重冻结当前效果，流式工作表后写出样式表。条件快照边界见[实现记录](conditional-formats.md)。

`axis_visibility.go`使用不可变压缩区间、事件扫描及rank/select生成显隐映射，源状态、默认零尺寸、组层级及本机覆盖分离。`row_projection.go`只对既有`RowOrder`的位置加掩码，不复制行序或重建逆向索引；4096位置分块，全显/全隐合并，混合块用位图。超驻留预算后使用`ELRPR001`校验映射，共用查询磁盘/文件数预算；每个调用者持独立引用，最后引用回收掩码及其原行序引用。`At/Iter`返回源索引位置，并非Excel行号。投影构建的行数/容量检查不能证明源身份，业务层另行绑定真实来源。

`server/row_view*`负责可见行任务、来源绑定、不可变快照及持久显隐设置。异步构建共用查询槽位，按Workbook对象/内容及路径身份、精确索引对象、Sheet、筛选和显隐摘要绑定；同表旧任务取消，迟到结果不能发布。配置位于用户配置目录`row-views`，复用`saved_config.go`封套与按路径锁，提交前核对预期修订号；Sync/替换失败保留旧设置和旧视图。服务最多4份拥有者快照、2个活动任务，调用者独立引用可跨清除、淘汰及退出继续读取；最后引用释放源固定、完整筛选及投影。源状态不写入用户偏好，临时显示不持久化。损坏偏好仍拒绝默认加载/持久保存；用户提供明确的非持久设置才可恢复显示，快照携带警告并保留原文件。`selection_snapshot.go`统一取得完整筛选与可见投影的组合引用；`selection_rows.go`在冻结前缀中跳过隐藏行，视口、复制、统计、计算取数及选区画像/检查通过可选`viewId`接入。手动源范围保持原语义，详见[实现与证据](source-fidelity.md)。

`selection_row_plan.go`用一个源区间和一个可视区间描述选区，与有界复制/统计共用端点及冻结规则。`AxisVisibility`、`RowOrder`和`RowProjection.IterRange`直接定位所需片段，混合位图逐字流式访问，避免为大选区展开行号或扫描整个前缀。`SourceRowReference`携带源行号及已知索引位置，共享单句柄读取器拒绝错位索引及伪造空白；原值/缓存编码不变。`export.RowSequence`是借用的只读行流，验证索引对象、声明数量及实际完整性。`server/export_rows.go`在排队前保留来源及选区组合引用，完整筛选与可见范围分开；物理连续区间沿原坐标映射保留合并，非连续/重排采用紧凑快照。命名视图v2仅保存成功快照的显隐设置，恢复时重建查询和投影，前端能力守卫拒绝部分应用；当前网格已启用v2。`row-views.js`拥有客户端任务及有界快照缓存，迟到响应按自己的任务ID清理；提交另核对来源/Sheet/筛选意图和视图身份。`row-visibility.js`与`geometry.js`使用压缩区间支持源行秩/选择及像素反查，主/冻结网格、方向键、选区和对应导出选项均已接入。分析工作区已通过同一快照接入来源选择，见[分析来源](analysis-sources.md)及[流式与界面记录](source-fidelity.md)。

普通及条件数值的常见定点显示共用源十进制舍入，General原值快路径保持，日期按源序列语义处理；不将原生Excel文本自动转数值。普通XF的显式apply=false委托named cell style，缺省仍使用单元格XF。搜索结果缓存v3拒绝旧显示产生的v1/v2命中，值索引、外部行编码和用户工作区不变。

数值、文本、布尔、错误及缺少公式缓存必须分开。源格式能力明确决定文本金额是否可用于隐式统计；原生 Excel 按源类型处理。显式公式转换和排序转换继续由对应功能负责。

格式转换复用已存在的分析计算列链路，只在用户运行带转换规则的查询时执行；不写回源、源缓存或字段类型。公式建议只解析当前计算返回的最多256字符文本，不新增源读取，不参与打开文件、索引或视口滚动。按钮把转换写进本行公式，不能隐藏地改变后续引用语义。

筛选视口的请求、缓存及在途覆盖都绑定筛选、可见行视图和实际冻结前缀。地址定位和键盘移动共用滚动几何，提交前核对工作簿、工作表、视图及操作意图。前缀改变后，新视口按源行重绑活动格，并清除仍基于旧行序的范围；离屏活动格由既有定位接口按需解析。

`server/query_admission.go`统一可取消的跨页面查询准入。需要提前捕获的请求在短读锁下保留来源，释放读锁后等待查询槽，读取前再核对快照。分析范围重建由入口先拿槽，联合来源直接借用该槽，冷列导航占槽扫描，已有列定位缓存继续直接命中。

## 大数据索引与扫描

工作簿适配器向 `conditional.RowAggregator` 提供严格递增的源行、选列与原始操作数。条件包负责计划与列的绑定、缺失行的处理、匹配和源序累加。分组写入器把受预算约束的小键集排序后写入同一磁盘格式，可以溢写后继续查询和累加。前缀记录保持精确有理数。统计专用行缓冲在同步消费后释放内容，普通视口和导出回调仍收到独立的行。

条件格式与数据规则共用不可变矩形索引。节点保存子树行列边界，条件视口在查找未命中时直接移到下一个可能有规则的列，只对实际候选格使用显示预算。分组更新、首个匹配和磁盘记录编码均由条件包内部维护。读取器按已观察的访问方向扩大或缩小预读窗口，遇到短读立即使该数据块失效。

源布局缓存 v10 记录工作表扩展 `ext` 的范围，保留 Office 2010 条件格式的命名空间。读取旧工作簿时跳过 v9 布局，按已验证的工作表 XML 重建。行索引和源值编码不变。`conditional_extensions.go` 按来源范围和扩展编号配对，图形规则使用统一的阈值、颜色和相对位置。参考 [Office 2010 数据条结构](https://learn.microsoft.com/en-us/openspecs/office_standards/ms-xlsx/88c5ca0a-3a34-4fad-8c91-fdb4550d3fe1) 和 [BIFF12 数据条记录](https://learn.microsoft.com/en-us/openspecs/office_file_formats/ms-xlsb/fdbd214e-30dd-405d-ae3d-dd849f00b351)。

频次、分布和统计公式共享访问限制。单个大矩形在计划中加入 `frequency` 或 `distribution`，以计划类型、范围及有序阈值区分统计文件。沿用分组记录编码，已有公式计划签名不变。按源位置解码后，统计写入端只持久化分组次数或所需的阈值。`npm run build:ui` 同步生成网格和 HTML 快照共用的离线图标，构建检查验证二者一致。

BIFF8 的 `conditional_biff.go` 在请求条件呈现时读取工作表自身的记录，先按原范围和编号绑定 [CFEx](https://learn.microsoft.com/en-us/openspecs/office_file_formats/ms-xls/60d13d2f-8eb7-41bf-975c-8a1a51ad58b6)，再将传统 CF 和 [CF12](https://learn.microsoft.com/en-us/openspecs/office_file_formats/ms-xls/3b6a364e-8c34-4830-a8b1-5a51476a9934) 交给统一的规则索引。[差异样式](https://learn.microsoft.com/en-us/openspecs/office_file_formats/ms-xls/a1141f1d-f607-45ef-b8dd-4a1f2b27b4f9)分别检查属性存在标志、忽略标志和扩展颜色。兼容函数名称只映射到条件公式引擎中的内置函数，外部链接和加载项均不执行。跨表未建索引时沿用源行解析与读取预算。判断公式是否存在直接使用 `HasFormula`，值判断仍须有可靠的缓存结果。

视口只为已经读出的行建立查找信息，顺序密集列直接定位，顺序稀疏列按列号查找。只有列序异常才建立位置表。物理源值和显示专用格独立，在一次视口请求内跨行引用只观察源值。

`SheetIndex` 通过 `RowIndex` 提供行数、按位置读取及顺序迭代。搜索取样使用 `FirstRows`，与完整索引共享原坐标、共享公式及映射的生命周期。索引最多在堆上保留 262,144 条偏移。超过阈值时，外部格式构建器先将偏移写入临时文件。原生和外部格式均在索引落盘后映射校验格式相同的只读记录，首次构建与缓存重开适用同一阈值。Windows 在映射使用期间拒绝在线清理。

当前源行索引写出`XLIDX009`，固定20字节偏移记录不变。原生OOXML的旧`XLIDX007/008`因正文范围规则修正而重建，优先重用CRC核验通过的原始XML；外部适配器旧索引仍可读，`ELNROW02`原值/类型编码不变。修正使内联文字的字体、注音及扩展子树不再伪装成值或延长已用区域；查询列缓存仅驻留内存，随Workbook重新创建，无需磁盘迁移。损坏、文件长度不符或越界时重建，重开大索引先核验真实文件长度再决定驻留或映射，避免伪造数量导致大额堆分配。

富文本使用独立`ELRICH01`样式侧文件，不把字体片段嵌入源值缓存。共享字符串首次解析捕获、后续只读映射复用；原文摘要、版本、范围及CRC校验独立进行。`RowReadOptions.RichText`显式请求呈现，分析/筛选/计算维持原读取；单次驻留读取的样式编码预算4MiB，流式访问按行重置，超限保留原文和真实呈现状态。此预算不代表整个Go/浏览器内存上限。详见[当前接入和未完成边界](source-fidelity.md)。

`richtext.js`共用网格与HTML复制的片段边界及安全字体；主网格和全部冻结窗格各有formats注入的8,192片段预算。视口/冻结缓存计入字体模型字节，跨Sheet保留另计片段DOM及旧模型；文本溢出搬移节点。范围复制逐行验证4MiB文字/公式及样式预算后才发布，浏览器另限制16MiB HTML，超限整次拒绝。HTML/XLSX沿公共流式访问者显式读取样式，XLSX不完整样式使任务失败且不发布下载。普通平铺内联值读取使用受限结构快路径，特殊XML回退同一参考解析器。

扫描、筛选、分析和导出复用统一流式读取，保持单个文件句柄和有界预读。超大数据模式阈值、筛选结果数量及容量由`formats`统一维护，前端仅使用注入配置，后端独立校验。

Windows源指纹进程内复用同时核验文件ID、时间、大小及只读`FSCTL_READ_FILE_USN_DATA`修订号，读取期间排除已有写入者；时间戳本身可能在快速改写时碰撞。无可靠修订号、查询失败或未知记录版本时完整哈希，不创建、启用或调整变更日志。此修订号只用于进程内复用，内容指纹域、持久化缓存与源文件解释不变。

## 验证与发布

F19的`analysis/quantile.go`由计算器和数据洞察共用精确分位秩/插值；`analysis/distribution.go`消费完整已排序流，仅保留五组边界与固定等宽计数。`workbook/SortRationalKeyStream`只接受有界内部整数/分数键，复用已有run编码、单调浮点比较提示及精确后备、合并与共享磁盘预算，不能用于扩大源文本资格。`server/profile.go`共用`sourceCellNumber`单次解释，手输源范围/完整筛选集合与可视拖选分别流式读取，不展开源行数组；绑定路径/内容/Sheet/精确索引与当前视图，沿用查询槽、源固定和独立formats预算。旧显示字段保持兼容，新增`*Exact`字段保存可计算精确值；频次有限状态与完整数值分布分开。`profile-model.js`验证完整封套/计数/区间后发布，`profile.js`沿用原弹窗按需计算，显示与容器变化只重绘已接受结果。当前证据见[值分布和分位数](value-distribution.md)。

F20的`server/cell_explanation.go`仅在显式POST时读取一个源格，复用查询槽、`selectionSnapshot`、精确索引和源固定；请求绑定内容/路径/Sheet/视图/筛选，读取前后验证。`source_read_budget.go`共用记录卡的源行预检与转义JSON计费，独立容量从formats注入；旧`GET /api/cell`跨表引用契约及缓存编码不变。数值资格调用`sourceCellNumber`，只解释既有规则；成功筛选快照和冻结保留状态独立展示。`CellView.sourceType/formula`共用记录卡及详情的类型/真实公式原文判断，`cell-explanation.js`以现有弹窗按需展示，来源/选格变化取消并拒绝迟到候选，不产生打开或滚动扫描。能力及证据见[单格解释](cell-explanation.md)。

F14将`analytics-charts.js`的分类/系列选择及绘制提取为无DOM的`prepare/describe/paint`，屏幕交互、离屏PNG和严格SVG记录器使用同一核心；`analysis-results.js`统一已完成指标投影。`chart-export-model.js`按字节编码完整已接受结果并生成标准CRC32/目录的有界ZIP，`chart-export-surface.js`只输出固定SVG元素/属性及系统字体，PNG单编码器在真实回调前不释放槽，等待者可取消。`chart-export.js`捕获独立结果/来源/显示快照，所有异步完成及两个下载入口检查同一意图，完整候选才共用图片Blob发布直接图片/ZIP链接，文件名只随已完成类型变化。三个场景复用同一导出器，界面只显示操作和必要结果，完整追溯信息保留在附件，不新建服务查询/源扫描或生产依赖。`display-format.js`统一最近文件、上传/索引、压缩包及两类导出的KB/MB/GB显示，复用Intl格式器并保留未知大小，不参与金额解释或统计。当前证据及边界见[图表导出](chart-image-export.md)。

F13的`analysis/quick.go`复用精确累加器，每列及同行差额只维护摘要与最多60个连续分段，不保留完整数列。`server/selection_quick.go`复用`selectionSnapshot`、`selectionRowView.plan`、已知源索引引用、单句柄读取、共享查询槽和源固定，排队/读前/完成均校验来源，读前累计源行字节、读取中累计所选原文字节。`sourceCellNumber`将既有资格判断和精确解析合并，不改变源文本类型规则。浏览器模型验证完整封套、互斥计数及分段覆盖，控制器只在显式运行时读取，复用数字呈现与图表；范围/身份变化清除，取消及失败不发布部分结果。边界与证据见[选区快速分析](selection-quick-analysis.md)。

F06的`server/record.go`消费已有可见行视图ID，复用`selectionSnapshot`、`selectionRowView`及精确索引，不另建整表映射或持久记录缓存。请求/响应绑定内容、路径、Sheet、筛选及视图；在共享查询槽和来源租约内用公共按源行批读取当前记录与显式字段行，返回原CellData、源坐标、独立行样式和状态。字段/字节/源行缓冲预算由formats统一注入，容量先检查、完整成功后才发布；源变化/过期/取消保留错误，不能退回另一个行序。当前后端与界面完成度分别记录在[实施说明](record-card.md)和[待办](improvement-progress.md)。

`ui/web/record-card-model.js`按真实CellData的可省略字段验证来源封套、连续字段、源坐标、末页和前后记录，不转换源字符串；`record-card.js`只保留当前完整字段页，候选验证及DOM构造成功后才替换。字段名/值使用formats注入的Unicode安全片段，全文弹窗按段显示并从完整模型复制；共享CellView显示值、公共剪贴板和带来源守卫的源格导航。文件路径、Sheet/epoch、精确索引对象、筛选、行视图及冻结前缀共同绑定请求；取消、失败和迟到响应不会替换已接受记录，切换来源清除模型。该记录卡不新增整表读取、数值格式器、格式名单或持久缓存。

`ui/web/printing-model.js`验证来源封套、源坐标、容量和整数物理切片，长度差值先以BigInt计算，最终有界CSS像素才转换为Number。`printing.js`拥有显式任务、候选首屏提交、页请求意图、来源/路径/Sheet守卫和释放；屏幕缩放不读取数据，切档/关闭清理任务。`printing-render.js`只绘制一页，复用CellView、RichText、条件呈现和公共边框优先级，源页眉字段仅以安全文字列出。数值宽度提示由公共CellView处理，主网格与冻结先解析合并宽度，测量复用有界字体/文字缓存和源对象WeakMap；提示不改写CellData，自动列宽读取完整源显示值。能力及所有容量从formats注入，不另建格式名单。用户边界见[分页预览](../user/printing.md)，当前证据见[工作包](printing.md)。

`go run ./tools/project check` 是本地、CI 和发布共用入口。`go.mod` 拥有工具链版本，`internal/buildinfo/version.go` 拥有应用版本，`tools/release-files.json` 拥有发布文档列表；禁止在脚本里再维护重复列表。

发布文件写入暂存目录，完整验证后原子替换；失败不破坏旧发布。单元测试、HTTP 集成、可选真实样本和桌面人工验收分开记录。前端已全面迁移至严格 TypeScript（5 层单向 DAG、`internal/ui/src/` 139 个生产模块与 94 个直接导入测试，零内部全局命名空间，经 `esbuild` 确定性打包为 `internal/ui/web/dist/{app,storage-recovery}.js` 嵌入单 EXE，详情见 [前端 TypeScript 架构与工程规范](frontend-typescript.md)）。后端 `server` 仍较大，后续根据实际变更按职责提取，不能用一次目录整理宣称全部架构问题已消失。

Windows 图标和应用清单由 `tools/icon` 生成同一个 COFF 资源，模板位于 `cmd/excellens/app.manifest`。模板版本由 `buildinfo` 注入，声明 PerMonitorV2（回退 PerMonitor）和 Windows Common Controls v6；托盘菜单与关于窗口继续调用系统原生控件。`build.ps1` 在 UPX 后通过同一工具读取 EXE 资源树，核对 Windows 实际加载的清单，避免只修改模板而遗漏打包资源。

### 筛选选项与查询缓存

- 列筛选按源序读取，浏览器按界面语言排序一次。低基数列用字典代码记录命中与未命中，完整扫描才发布列缓存。首次整列读取按出现顺序汇总字典代码的频次，包括被查找条件排除的值。后续先按原行号二分定位表头，起点相同且整组计数符合容量时直接读取频次。切换表头、可能截断或转为普通字符串列时，仍按原行序统计至截断点。仅在候选和输入都只含 ASCII 或基本汉字时使用本地小写匹配，其他输入由 Go 的 `searchtext` 解释。高级匹配交给 `searchdsl`。
- 完整列表的 `setId` 只用于同一快照内返回命中下标。界面按原响应顺序还原，再从已排序列表提取命中项。淘汰后回退到原值响应。截断列表仍从原列搜索。
- 选项的 JSON 转义正文超过 43 字节时，后端提供稳定的 `valueId`。它组合原文、Excel 简单大小写折叠文本各自 SHA-256 的前 128 位，以无填充 URL Base64 编码。普通集合按折叠键匹配，精确集合按原文键匹配。摘要判等有理论碰撞可能。`values` 保留短文本和旧规则，与 `valueIds` 合计最多 2,500 项。标识不依赖短期缓存，任务、排序和命名视图可重放。单列 2,500 个标识约 115 KB，请求仍为 8 MiB，恢复任务定义仍为 128 KiB。
- 快速搜索按源顺序同时限制 500 项和 16 MiB。短文本按转义上界预留，长文本逐字节核算。每个并行批次先计量再追加，超过 256 KiB 的单行交回顺序读取端，从上一完整行继续。跨表预读在第 500 条之后超限时，按剩余额度重读尚未确认的行。浏览器缓存最多 32 组，合计按 UTF-16 和对象开销估算 16 MiB。
- 搜索状态响应含元数据最多 17 MiB。进度及小结果与大结果各有四个全局写入槽。命中不超过 64 项且任务字段和命中原文合计不超过 8 KiB 时，走轻量通道。分流阈值只决定排队位置，不截断命中。长轮询结束后再申请槽位，等待时不持有任务锁或借用结果。取得轻量槽后在同一读锁内复核并取快照，期间增长超限则先归还轻量槽再等待大响应槽。写入前释放任务锁，响应结束归还借用和槽位。这些预算各自独立，不能用来推算进程总内存。
- `querycache` 的进程级预算为 256 MiB。列、选项和导航缓存共用全局及各自的 LRU。单工作簿列缓存最多 96 MiB，单列最多 64 MiB。每个会话的选项最多 64 MiB 和 64 组，单组采集上限 32 MiB。估算包含字符串、切片容量和索引，重复引用可能保守重计。快速搜索结果和筛选行序、规则在发布时预留空间，筛选快照共享一次计费，最后一个引用关闭才归还。列、选项和导航数据在借用期间持续计费，即使键已被淘汰、替换或清空，也要等最后一位使用者释放。预算不包含在途扫描的其他临时分配、磁盘映射和浏览器内存。全量搜索、排序临时文件和 SQL 固化仍走原有磁盘配额。
- 选项响应额外共享 4 个并发槽和 96 MiB 字节预算。冷扫描预留 32 MiB 选项文本和 1 MiB 编码及描述符开销，生成列表后按实际文本量退还差额。缓存命中直接按实际文本量和固定开销计费。响应结束才归还额度，慢客户端不会占用查询槽和工作簿锁。大字段按 UTF-8 边界分块转义，避免为整包 JSON 分配双份缓冲。
- 筛选发布先尝试常规预算。空间不足时按时间从早到晚检查同一会话中已被更新结果替代的历史，保留每张工作表的最新结果和其他消费者持有的快照。只有能腾出足够空间时才在预算锁内交换租约。普通数量清理也跳过仍在用的结果和刚发布的候选。
- 下拉选项、按值筛选和排序在草稿上修改。服务端任务完成后，先准备行视图和首屏分块，再复核工作簿、工作表、请求和行视图序号。成功后同步更新网格、条件和排序，最后释放旧结果。拒绝、取消及读取失败均保留已确认的条件。清除筛选也先准备原行序首屏。

### 导出如何保持一致

- `export/engine.go` 校验范围、容量和选项，再选择输出格式。`rows.go` 负责按原行号取数和映射输出坐标，`row_window.go` 可以直接跳到上次确认的位置。
- 普通导出和断点续导共用 `text_rows.go` 的记录编码和 `xlsx_cells.go` 的工作表行编码。两条路径都由 `source_values.go` 检查公式结果。JSONL 单独记录缺失状态。旧输出如果可能已经丢失公式结果或写入超长 XLSX 文本，就不能拼到新文件里。此类输出游标使用 v2，JSONL 和非 XLSX 公式文字仍用 v1。输入快照与来源缓存编码不变。
- `export.Resume` 按记录批次或完整工作表保存进度，`AssembleResume` 从已确认的内容重建文件。HTML 记录未完整呈现的数量，XLSX 还要恢复样式表和已分配的样式编号。`checkpoint.AdvanceStream` 负责配额和分块写入，只有数据同步到磁盘、清单提交成功才确认。提交结果不确定时不重放写入。
- `server/export_checkpoint_journal.go` 在写入前后核对来源和进度。`export_checkpoint_tasks.go` 负责任务排队、取消和资源释放。完成的任务可以重新生成下载文件，无需追加进度。
- `server/export_file.go` 先写临时文件，检查写入、同步和关闭结果，再通过 `localstore.PublishNewFile` 发布。Windows 使用不替换目标的移动操作，其他平台用同目录硬链接。写入时同步生成每 256 KiB 的 SHA-256，摘要随下载任务保留。`server/export_proof.go` 先核对句柄的身份、长度和修改时间。普通单段请求预检覆盖块，变更提示变化、完整下载和多段请求时核验全部。完整验证过的受保护句柄可按可靠文件修订复用。无法排除并发写入时，从校验过的块缓冲发送，传输中发现内容变化则停止读取。
- 在新标签页查看审计报告时，直接从校验句柄分块读取 CSV，使用同一字节流计算工作簿指纹并识别布局。后续预览和重建索引重新核对文件身份，交给解析器的每一块内容都必须通过发布时的 SHA-256 校验。最近文件在兼容的 v1 记录中增加报告类型和有序分块摘要的 SHA-256，重开后从同一读取流恢复清单，与保存的摘要和原指纹比对。导出目录内可识别的旧报告没有证明时要求重新生成。校验以本机记录可信为前提。普通工作簿指纹、行缓存和搜索缓存编码保持不变。
- 筛选首屏同时绑定工作簿、工作表、查询、行投影、视口代次、行列几何版本、冻结和显示参数。普通筛选遇到布局变化会复用行投影并重读首屏。命名视图以独立几何对象测量首屏，数据就绪后同步提交布局。跨表准备失败时，仅在该导航仍有效时恢复原表。

F21恢复目录的原文件打开由`server/task_checkpoint_open.go`先验证预期修订、来源/规则绑定及内容，再通过共享安装生命周期原子拒绝迟到候选；列表不读来源。可选原文件显示名受清单校验但不计入绑定，旧定义哈希兼容。`task-recovery-model.js`保留字符串修订，控制器只显式启动并交还原搜索/筛选/导出拥有者；关闭、切档或新意图后的迟到启动仅取消自己返回的jobId，不丢弃持久确认点。集合/排序恢复使用进度视图，不伪装成简化单值规则编辑器。


### 计算对照库

`internal/server/testdata/calculator-native/` 中的源表 XML 和用例供原生采集器和 Go HTTP 回归共同读取。在安装 Excel 和 pywin32 的 Windows 机器上运行 `python tools/qa/calculator_native_excel.py`，脚本使用独立 Excel 实例和新建的合成工作簿，按 Formula2 计算，以 Value2 和错误类型记录结果。Go 测试复核输入 SHA-256、函数清单、日期系统、结果类型、数值和错误码。一般浮点容差为 2×10⁻¹² 乘以 max(1, |期望值|)，该 XIRR 现金流的绝对容差为 10⁻⁸。预期产品差异在对照测试中逐项声明。重放命令为 `go test ./internal/server -run TestCalculatorExcelReference`。

格式适配器继续以 Workbook、CellData 和 SourceLayout 作为迁移边界。索引构建与查询消费方按同一索引身份交接；编辑事务按已确认修订、计算缓存按来源及修订交接。后续拆分随各自的实际功能变更安排，并复用对应读写、取消和撤销回归。

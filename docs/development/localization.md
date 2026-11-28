# 界面语言与消息目录

六种语言的 UTF-8 消息目录位于 `internal/i18n/catalogs/`，以简体中文目录的消息 ID 和参数为基准。Go 将目录和页面模板嵌入可执行文件。每个页面只附带当前语言所需的脚本消息，静态标签及辅助属性由 Go 的 HTML 模板渲染。浏览器按语言偏好顺序匹配，自动模式下托盘读取 Windows 显示语言。固定选择保存在本地设置，可随本地数据备份迁移。

## 修改文案

- 选用能说明用途的稳定消息 ID。静态界面使用 HTML 模板的 `.T`，TypeScript 使用 `t` 或插入 HTML 的 `th`，Go 使用 `Locale.Text`。共享消息适用于语义相同的控件。
- 将整句及具名参数放进目录，例如 `{count}` 和 `{fileName}`。各语言可以按语法调整顺序。字节、日期和应用统计的呈现使用选定语言。工作簿中的值、公式、表名、源坐标、可移植工作产物和原始诊断按来源保留。
- 在操作和任务状态中传递稳定字段。HTTP 业务错误通过 `writeMessage` 或 `writeFailure` 输出 `error` 以及可用的 `code`。异步阶段在响应时渲染，历史记录中的原诊断保留原文。新文本及模板参数优先通过现有组件填入。
- 翻译前查看调用位置，确认对象、操作、界面空间，以及数量或单位的实际来源。按钮用动词，标题用名词短语，失败消息保留原因和可执行的恢复方式。

## 电子表格术语

| 含义 | 简体中文 | 繁體中文 | English | 日本語 | 한국어 | Русский |
| --- | --- | --- | --- | --- | --- | --- |
| 工作簿文件 | 工作簿 | 活頁簿 | workbook | ブック | 통합 문서 | книга |
| 工作簿中的表页 | 工作表 | 工作表 | worksheet | ワークシート | 워크시트 | лист |
| 工作表切换控件 | 工作表标签 | 工作表索引標籤 | sheet tab | シート タブ | 시트 탭 | ярлык листа |
| 表格中的一格 | 单元格 | 儲存格 | cell | セル | 셀 | ячейка |
| 水平单元格序列 | 行 | 列 | row | 行 | 행 | строка |
| 垂直单元格序列 | 列 | 欄 | column | 列 | 열 | столбец |
| 单元格构成的区域 | 单元格区域 | 儲存格範圍 | cell range | セル範囲 | 셀 범위 | диапазон ячеек |
| 当前选中的范围 | 选区 | 選取範圍 | selected range, selection | 選択範囲 | 선택 범위 | выделенный диапазон, выделение |
| 分开选中的多个范围 | 不连续选区 | 不相鄰的選取範圍 | nonadjacent ranges | 離れた選択範囲 | 떨어진 선택 범위 | несмежные диапазоны |
| 计算选区摘要 | 选区统计 | 選取範圍統計 | selection statistics | 選択範囲の集計 | 선택 범위 집계 | статистика по выделенному диапазону |
| 原始工作表中的行 | 源行 | 原始列 | source row | 元の行 | 원본 행 | исходная строка |
| 显示在当前视图中的行 | 可见行 | 可見列 | visible row | 表示行 | 표시 행 | видимая строка |
| 数据记录的属性 | 字段 | 欄位 | field | フィールド | 필드 | поле |
| 数据记录 | 记录 | 記錄 | record | レコード | 레코드 | запись |
| 合并表格中的格 | 合并单元格 | 合併儲存格 | merge cells | セルの結合 | 셀 병합 | объединение ячеек |
| 滚动时固定行列 | 冻结窗格 | 凍結窗格 | freeze panes | ウィンドウ枠の固定 | 틀 고정 | закрепление областей |
| 按条件限制可见数据 | 筛选 | 篩選 | filter | フィルター | 필터 | фильтр |
| 调整记录顺序 | 排序 | 排序 | sort | 並べ替え | 정렬 | сортировка |
| 工作表表达式 | 公式 | 公式 | formula | 数式 | 수식 | формула |
| 公式使用的格地址 | 单元格引用 | 儲存格參照 | cell reference | セル参照 | 셀 참조 | ссылка на ячейку |
| 已定义名称的区域 | 命名区域 | 已命名範圍 | named range | 名前付き範囲 | 명명된 범위 | именованный диапазон |
| 按规则应用样式 | 条件格式 | 條件式格式設定 | conditional formatting | 条件付き書式 | 조건부 서식 | условное форматирование |
| 按维度汇总的表格 | 数据透视表 | 樞紐分析表 | pivot table | ピボットテーブル | 피벗 테이블 | сводная таблица |
| 交换行列 | 转置 | 轉置 | transpose | 行列の入れ替え | 행/열 바꿈 | транспонирование |
| 将剪贴板数据写入格 | 粘贴 | 貼上 | paste | 貼り付け | 붙여넣기 | вставка |
| 撤回已执行操作 | 撤销 | 復原 | undo | 元に戻す | 실행 취소 | отмена |
| 独立创建并可编辑的文件 | 编辑副本 | 編輯副本 | editing copy | 編集用コピー | 편집용 복사본 | копия для редактирования |
| 备份交付前的临时目录 | 暂存目录 | 暫存目錄 | staging directory | 一時保存フォルダー | 임시 저장 폴더 | каталог временного хранения |

表中是术语原形。句子依各语言语法变格和调整语序。繁體中文的「列／欄」对应简体中文的「行／列」。用调用中的坐标和对象区分格、行、列、字段与记录。选区是单元格范围。报告耗时或容量时按实际单位翻译。公式错误标识、文件扩展名、源值和参数名按原样保留。[简体中文](https://support.microsoft.com/zh-cn/excel/select-specific-cells-or-ranges-in-excel) · [繁體中文](https://support.microsoft.com/zh-tw/excel/select-specific-cells-or-ranges-in-excel) · [English](https://support.microsoft.com/en-us/excel/select-specific-cells-or-ranges-in-excel) · [日本語](https://support.microsoft.com/ja-jp/excel/select-specific-cells-or-ranges-in-excel) · [한국어](https://support.microsoft.com/ko-kr/excel/select-specific-cells-or-ranges-in-excel) · [Русский](https://support.microsoft.com/ru-ru/excel/select-specific-cells-or-ranges-in-excel)

## 数量和格变化

- 有数量变化的消息使用 `{"plural":"count","forms":{...}}`。各目录用同一参数名，按语言提供完整句子的所有类别。英语用 `one`、`other`，俄语用 `one`、`few`、`many`、`other`，中日韩用 `other`。调用传原始非负整数。TypeScript 使用 `number`，Go 支持全部有符号/无符号整型。浏览器按界面地区格式化计数。[Unicode CLDR 复数规则](https://www.unicode.org/reports/tr35/tr35-numbers.html#Language_Plural_Rules)
- 复数类别决定使用哪条译文，格由译者按完整句子处理。例如俄语「未保存 1 格」用 `Не сохранена 1 ячейка`，「粘贴到 1 格」用 `Данные вставлены в 1 ячейку`。涉及彼此独立的行、列、格数量时，可采用「标签加数值」或清晰的尺寸格式。
- 前端拼接多段提示、列表、括号说明或键值对时，统一使用 `internal/ui/src/core/i18n.ts` 中的语种自适应辅助函数（`joinClauses`、`joinList`、`joinSentences`、`withParen`、`labelPair`、`joinColumns`），避免在英文、韩语和俄语界面中出现全角中文标点。Go 端模板插值采用单遍线性扫描，不对替换后的值再次解析占位符。
- 如需调整消息 ID，按真实操作命名，先检查调用、HTTP 错误码和持久记录。相同场景复用同一条消息，如多选状态栏统一使用 `ui.selection.rangeCount`。

## 校对和回归

逐条查看被改消息的实际使用位置，核对六种语言中的对象、动作、数字、单位及后续操作。在窄栏里检查短标签，在错误和结果提示里检查完整句子。数量回归至少覆盖俄语的 0、1、2、5、11–14、21、22 和一项千位分组数，并检查英语单复数。

`npm run generate:messages` 校验各目录的 ID、占位符、复数类别、公式错误标识、已知术语误译（含选举词义、格数误写为行列、暂存目录误写为标签目录、耗时单位误译、动词「应用」误译为应用软件名词、`KiB`/`MiB`/`GiB`/`TiB` 二进制单位、日语残留中文词、非 CJK 语种全角标点及英文/俄文残留汉字），再生成 TypeScript 参数类型。改动消息调用或运行时后，用 `npm run build:ui` 更新内嵌产物，运行 `go run ./tools/project check`。Windows 可用 `tools/qa/language_preferences.cjs` 复测实际服务与无头浏览器。

## 语言切换

托盘、服务及页面共用语言设置。页面从响应中获取语言并随请求携带，任务结果可供不同语言的标签页查看。空闲首页监听界面设置变更，各标签页按自己的浏览器偏好协商。工作簿标签页保留加载时的语言，在返回首页时切换。浏览器的语言自动匹配使用 BCP 47 语言标签，托盘读取 Windows 用户显示语言列表。[HTTP 语言协商](https://www.rfc-editor.org/rfc/rfc9110.html#name-accept-language) · [Go 语言匹配器](https://pkg.go.dev/golang.org/x/text/language) · [Windows 显示语言](https://learn.microsoft.com/en-us/windows/win32/api/winnls/nf-winnls-getuserpreferreduilanguages)

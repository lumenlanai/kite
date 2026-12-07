// Package leadplan 保存**领队计划的结构化输出契约**。
//
// 🔴 它单独成包只为一件事：让 relay（生产上真的拿它去跑 CLI 的那一方）与 daemon 的真机门
// （证明「这样的 schema 拿去跑真 CLI 确实跑得通」的那一方）用**同一份字面量**。
//
// relay 与实际调用 CLI 的测试使用同一份 schema。
// 共用结构确保端到端测试会覆盖生产 schema 新增的字段。
package leadplan

// Schema 是发给 CLI 的 JSON Schema。四家能按它约束形状；其余五家靠上面的自校验。
//
// 🔴 **每一个对象的 required 必须列全它的 properties，可选字段用 `["x", "null"]` 表达**
// 这不是风格，是 codex `--output-schema` 那条路的硬性入口条件：它把 schema
// 交给 OpenAI 结构化输出的严格模式，少列一个键就整条调用 400 退回——
//
//	invalid_json_schema: In context=('properties','verdicts','items'), 'required' is
//	required to be supplied and to be an array including every key in properties.
//
// 生产上它的样子是：领队每次起来跑 7 秒被打回，两次之后行动跳出来问「第一版安排没能定下来」，
// 用户点「再试一次」再撞同一堵墙——一场行动一步都开不出去，而每一层日志都只说「进程失败」。
//
// 反过来 Anthropic 侧不要求列全，所以严格形态**两家通吃**：只留这一份，不按 vendor 变形。
// minItems 严格模式是接受的（同日实测），relaxPlanSchemaMinItems 那道守卫照旧成立。
const Schema = `{
  "type": "object",
  "required": ["objective", "summary", "noWorkNeeded", "noWorkReason", "answer", "fieldNotes", "verdicts", "nodes"],
  "additionalProperties": false,
  "properties": {
    "objective": {"type": "string"},
    "summary": {"type": ["string", "null"]},
    "noWorkNeeded": {
      "type": ["boolean", "null"],
      "description": "只有在「这件事根本不需要派活、你自己已经把答案给全了」时才置 true，并把完整答复写进 answer。默认 false / null。注意：置 true 意味着这场行动就此结束，不会再有任何一步被执行——所以只有当你交出的确实是**结论**（而不是你打算怎么做、正在做什么）时才用它。"
    },
    "noWorkReason": {
      "type": ["string", "null"],
      "description": "取值只有两个：\"not_needed\" 或 \"cannot_plan\"。置了 noWorkNeeded=true 时**必须**给其中一个，两者给用户的交代完全不同。not_needed：这件事不用派活，答案就在 answer 里，这场行动算办成了。cannot_plan：你**规划不出可派发的节点**——没有合法目标、硬约束把候选全排除、要动的东西无人值守拿不到。那不是办成，是一件事都没做成；answer 里要说清缺的是什么、用户下一步该做什么。没置 noWorkNeeded 时留 null。"
    },
    "answer": {
      "type": ["string", "null"],
      "description": "交给用户的结论。**这场行动就此结束时必须填**——两种情形：① noWorkNeeded=true（不用派活，答案就在这段话里）；② 这一版计划里所有步骤都已到终态、你也不再新增步骤（活干完了）。写给一个没看过任何报告的人：这件事最后怎么样了、结论是什么、他还需要自己做什么。别复述过程，也别写「详见各步报告」。还有步骤要继续做时留 null。"
    },
    "fieldNotes": {
      "type": ["string", "null"],
      "description": "写给**下一轮的你自己**：这一轮已经查清楚、而且下一轮还用得上的现场事实。你是一次性调用——下一轮是一个全新的你，它不知道你这轮读过什么。适合记的是**这场行动期间基本不会变**的东西：用户的设备上有哪几台机器、各自装了什么、目标仓库在每台机器上的路径、这场活的基线提交、已经读过的文档编号与版本、方法论里对这件事真正起作用的那两三条、以及你已经排除掉的可能性（「mac 上没有这个目录，别再考虑它」）。不要记会变的东西（分支 HEAD、文件内容、谁在忙、某一步跑到哪了）——那些下一轮必须现场重看，写进来只会让它照着过时的前提往下拟。也不要把整轮的过程抄进来：它是给下一轮省时间的，不是日志。每一轮交回**完整的一份**（上一版会被整个替换），可以增删改；没有值得记的就给 null。"
    },
    "verdicts": {
      "type": ["array", "null"],
      "items": {
        "type": "object",
        "required": ["nodeId", "decision", "reason"],
        "additionalProperties": false,
        "properties": {
          "nodeId": {"type": "string"},
          "decision": {"type": "string", "enum": ["accept", "changes"]},
          "reason": {"type": ["string", "null"]}
        }
      }
    },
    "nodes": {
      "type": "array",
      "minItems": 1,
      "items": {
        "type": "object",
        "required": [
          "id", "title", "objective", "acceptanceCriteria", "concurrencySafe",
          "model", "effort", "actionScopes", "taskKind", "codeProjectId",
          "recommendedTargets", "fallbackTargets", "dependsOn", "redo", "skip",
          "writesFiles", "independentReview"
        ],
        "additionalProperties": false,
        "properties": {
          "id": {"type": "string"},
          "title": {
            "type": "string",
            "description": "这一步的名字：一句 16 字以内、能让人一眼认出这件事的短话（例：「复现回执缺陷」「独立验证修复」）。界面上的步骤列表与执行会话名都取它。不要写背景、条件、限定语与路径。🔴 **已经在计划里的那一步，名字原样抄回来**：用户是按名字认这几步的，同一件事换个说法对他没有任何新信息，只会在界面上多出一行「第 N 步改为…」（2026-09-04 生产实证：两步在四版计划里各被改名三次，做的始终是同一件事）。要改名只有一种情形——那一步你置了 redo、要推倒重做，做的事本身变了。"
          },
          "objective": {
            "type": "string",
            "description": "这个节点要达成什么：背景、验收细节、路径与 JSON 都写在这里，写多长都可以。它不是名字——名字写在 title 里。"
          },
          "acceptanceCriteria": {
            "type": ["array", "null"],
            "items": {"type": "string"},
            "description": "这一步**做成什么样才算过**。每条都要能被现场事实判定通过或不通过——「代码质量良好」不是判据，「go test ./... 退出码 0」是。🔴 判据必须与这一步 objective 里给的规矩一致：objective 说了要保留、要跳过、不许碰的那些东西，它们保持原样就是**通过条件**，不许在验收里被写成「还没做完」或「遗留项」。两处一打架，执行体会照字面把「按要求保留下来的东西」判成「目标未达成」，交回一份自相矛盾的报告，而你要再花一整轮去纠正它（2026-09-04 生产实证：四条合同明确要求保留的分支，被独立审查判成「整体清理未完全达成、不放行」，领队为此多花 861 秒）。独立审查（independentReview）这一步尤其要当心：它的判据是**被审那一步的合同**，不是你另起的一套标准。"
          },
          "concurrencySafe": {
            "type": ["boolean", "null"],
            "description": "这一步可不可以**和别的步同时跑**。true = 可以，云鸢会把「依赖都满足了、并且都标了 true」的步骤一起派出去，同时最多跑几个由用户的并发额度决定；false 或留空 = 它独占一轮，前后都不与别人并行。判据只有一条：**这一步会动的文件、目录、端口、容器、数据库，会不会和另一步撞上**。只读的调查、各写各文件的实现、在各自独立工作目录里跑的测试，都可以标 true；同一目录里改同一批文件、共用一个端口或库、要独占 git 索引（提交 / 切分支 / rebase）的，标 false。不确定就标 false——但**别把整份计划都标成 false**：那会让用户的并发额度整个闲置，本来二十分钟跑完的活要跑一小时。真想让几步并行，就在它们各自的 objective 里写清用哪个独立工作目录（例如各开一个 git worktree），彼此不碰对方的文件。"
          },
          "model": {
            "type": ["string", "null"],
            "description": "默认留空。用户已经在设置里为每台机器选好了要用的模型，留空就按那个跑。这一步被你打回过、或者它明显重于那台机器的默认档位时，可以为它换一个——但**只能从目标清单里那一行列出的可换模型中原样挑一个**，清单里没有的写法一律不要写（各家标识互不通用，猜一个近似写法会被目标 CLI 直接拒绝）。清单里没列出可换的，就留空。"
          },
          "effort": {
            "type": ["string", "null"],
            "description": "默认留空，同样按用户在设置里选好的档位跑。这一步要想得更深或更浅时可以填，同样**只能从目标清单里那一行列出的可换思考深度中原样挑一个**。清单里没列出可换的，就留空。"
          },
          "actionScopes": {
            "type": ["array", "null"],
            "items": {"type": "string"},
            "description": "这一步**会动到什么**，照实写。可选值只有这七个：readOnly（只读）、workspaceWrite（改工作区里的文件、跑构建与测试）、vcsPush（往远端推分支）、release（合入 main、打 tag、发布）、production（生产投放、连生产环境）、credentials（取用凭据）、destructive（不可逆删除、force、改写历史）。写漏了这一步会在派出去之前被拒（会告诉你缺哪一项），写多了只会让它更早停下来等人——两种都比派出去跑完一小时才发现做不成便宜得多。后四项属于要人拍板的事，标了就不会无人值守地跑。留空按只读或工作区可写推断。🔴 readOnly 的边界说的是**被核对的那些东西**：仓库的文件与提交、远端分支、工作区里的内容一个都不许改（不 fetch / prune / push / checkout / 切分支、不改文件、不提交）。它**不包括**执行体自己在系统临时目录里的中间笔记——那既不改变现场，也是它给你留下可核对证据的常规做法。所以不要在 objective 里把它收紧成「不做任何写操作」「不得创建任何文件」：你同时还要它交出逐条证据，两句话合起来是做不到的（2026-09-04 生产实证：独立审查把命令输出存进一个临时目录再逐条比对，事实核对 40/40 全过，却因为「违反只读」被打回返工，整整多花十二分钟）。真要禁掉某个具体位置，就点名那个位置，例如「不要在被核对的仓库里留下任何文件」。"
          },
          "taskKind": {
            "type": ["string", "null"],
            "description": "这一步属于哪一类活。只能从上面目标清单里出现过的类别词中原样选一个（那是用户自己写下的说法），不要自己发明近义词——发明出来的词与用户写的对不上，等于没标。清单里没有合适的词就留空；留空不影响这一步被派出去。"
          },
          "codeProjectId": {
            "type": ["string", "null"],
            "description": "这一步在**哪个仓库/工作目录**里干活。只能从上面「可用的工作目录」清单里原样挑一个 id；留空 = 用这场行动默认的那个目录。⚠️ 一场行动常常要动好几个仓库（改 A 仓的实现、核对 B 仓的契约），而**目录只能在这里表达**：写在 objective 里的「工作目录固定为 xxx」不会有任何效果——执行体仍会被放在默认目录里开工，然后读到一段自相矛盾的任务书。跨机器的步骤同理：同一个 id 在每台机器上各自对应它本地的路径，云鸢按目标机自动取。清单里没有你要的那个仓库，就说明这些设备上还没登记过它——那时不要硬写一个 id（写了这一步会派不出去），改在 objective 里说清需要用户先登记。",
            "maxLength": 64
          },
          "recommendedTargets": {
            "description": "打算把这一步派给谁（至少给一个）。此刻在忙的目标照样可以选——云鸢会排队，不会因此把这一步判失败。",
            "type": ["array", "null"],
            "items": {
              "type": "object",
              "required": ["machineId", "agent"],
              "additionalProperties": false,
              "properties": {"machineId": {"type": "string"}, "agent": {"type": "string"}}
            }
          },
          "fallbackTargets": {
            "type": ["array", "null"],
            "items": {
              "type": "object",
              "required": ["machineId", "agent"],
              "additionalProperties": false,
              "properties": {"machineId": {"type": "string"}, "agent": {"type": "string"}}
            }
          },
          "dependsOn": {
            "type": ["array", "null"],
            "items": {"type": "string"},
            "description": "这一步**必须等哪几步做完才能开始**，填它们的 id。只填**真的**有先后关系的：后一步要读前一步产出的文件、要基于它的提交、要拿它的结论才能动手。**不要为了看起来有条理就把所有步骤串成一条直线**——那是最慢的一种排法，并发额度全闲着，而且中间一步卡住后面全停。没有前置就给空数组，它们会一起开跑。真依赖的例子：独立审查要等被审的活做完、推送与转评审要等审查通过。假依赖的例子：两个改不同文件的实现步骤、两组互不相干的测试、一边写代码一边写文档。"
          },
          "writesFiles": {
            "description": "这一步**会不会改动文件**（新建 / 修改 / 删除文件，提交、切分支、打 tag 也算）。会就填 true，纯读代码、翻目录、跑只读命令、只是核实一件事、只产出结论的填 false。🔴 填 false 的步骤**不要排进计划**——只读的调研与核实你自己这一轮就做得了（你有读代码、翻目录、跑只读命令的权限），而且你在拟这份计划时本来就在读同一个仓库。为它派一个执行体，等于让另一个人从零重新认识一遍现场，再把结论讲给你听：那一次调用的钱、时间和「它看到的和你看到的不一样」的风险，全是白付的。唯一的例外是独立审查（见 independentReview）。所以：只读的活，把结论直接写进你的 summary 或 answer；要动文件的活，才排成节点派出去。",
            "type": ["boolean", "null"]
          },
          "independentReview": {
            "type": ["boolean", "null"],
            "description": "这一步是不是**独立审查**：由另一个执行体去核对前面那些活做得对不对。只有这一种只读的步骤该被派出去——独立性本身就是它的目的，把它并回你自己，等于写计划的人给自己打分。它照旧要 dependsOn 被审的那几步。不是审查就留 null。"
          },
          "redo": {
            "type": ["boolean", "null"],
            "description": "这一步**已经验收通过，而你现在要把它推倒重做**时置 true；其余一律留 null。⚠️ 刚交回报告、还在等你裁决的那一步**不要**用它——那种情形把裁决写成 changes 就够了，云鸢会让**同一张工单**按你的理由再跑一次，返工次数数得准、你写的理由也带得过去；给了 changes 又置 redo 会让那张单作废、次数从 1 重新数，校验会拦下来。已经做完的步骤默认不会重做——你把它原样保留在计划里只是让云鸢带上它的完成状态，光改标题或改 objective 都不会让它重来；置 redo 时在 objective 里写清这次要补什么。只在 summary 里写「打回」两种都不算数，那句话不会让任何一步重新跑起来。redo 会派一次全新的执行（它自己的返工次数从头算）。"
          },
          "skip": {
            "type": ["boolean", "null"],
            "description": "这一步**不做了**时置 true；其余一律留 null。用户说「这步跳过」、或者你判断它已经没有必要再做，就用它——云鸢会把这一步就地标成「已跳过」，不派执行体、不问授权、也不再计入还没做完的步骤，依赖它的后续步骤照常往下走。⚠️ 不要用「改个标题 + 在 objective 里写记为 SKIP」来表达跳过：那仍然是一个要被派出去的步骤，它照旧会因为动作面停下来问用户要授权——为一件什么都不做的事要用户签字。跳过的步骤**不要**留任何 actionScopes（它什么都不动），也不要同时置 redo。"
          }
        }
      }
    }
  }
}`

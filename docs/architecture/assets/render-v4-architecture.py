from pathlib import Path
from PIL import Image, ImageDraw, ImageFont
import math
out=Path(__file__).resolve().parent
def canvas(title,sub,h):
    global im,d
    im=Image.new("RGB",(1680,h),"#f5f7fb")
    d=ImageDraw.Draw(im)
    d.rectangle((0,0,1680,132),fill="#102940")
    txt(56,20,title,45,"white",True)
    txt(58,88,sub,23,"#bddeee")
def txt(x,y,s,n=24,c="#172f47",bold=False):
    d.text((x,y),s,font=ImageFont.truetype("C:/Windows/Fonts/"+("msyhbd.ttc" if bold else "msyh.ttc"),n),fill=c)
def group(x,y,w,h,title,fill="#e6eef7"):
    d.rounded_rectangle((x,y,x+w,y+h),20,fill=fill,outline="#b8cada",width=2)
    txt(x+22,y+12,title,25,bold=True)
def box(x,y,w,h,title,lines,color="#176a91"):
    d.rounded_rectangle((x,y,x+w,y+h),12,fill="white",outline="#bfd0df",width=2)
    d.rounded_rectangle((x+12,y+14,x+18,y+h-14),3,fill=color)
    txt(x+31,y+9,title,25,color,True)
    for i,line in enumerate(lines):
        txt(x+31,y+47+27*i,line,20)
def route(points,label=None,at=None,color="#396480"):
    d.line(points,fill=color,width=4,joint="curve")
    (a,b),(x,y)=points[-2:]
    t=math.atan2(y-b,x-a)
    d.polygon([(x,y),(x-13*math.cos(t-.55),y-13*math.sin(t-.55)),(x-13*math.cos(t+.55),y-13*math.sin(t+.55))],fill=color)
    if label: txt(*at,label,19,color)
canvas("AegisOps V4  产品系统架构","实现基线  main / 45248fb     ·     箭头表示请求、调用或数据访问方向",1104)
group(42,158,1596,159,"产品入口")
box(64,209,489,84,"浏览器 · Web 工作台",["巡检与报告 · 问诊 · 审批 · 平台管理"])
box(595,209,489,84,"aopsctl · 本地命令",["巡检与问诊 · 独立 MCP server 入口"])
box(1126,209,490,84,"Kubernetes CronJob",["按配置定期巡检"])
group(42,379,1068,485,"Web 平台运行边界")
box(65,434,1020,84,"Web 接入",["standard 由 Web 转发至 Backend；minimal 由 Backend 提供内嵌页面"])
box(65,552,1020,84,"Backend · HTTP API / SSE",["身份与会话 · 集群管理与授权 · 巡检任务、报告与审计 · 问诊事件"])
box(65,674,485,110,"巡检管线",["采集与规则 → 关系与证据 → 故障聚合","确定性诊断 → 可选模型增强 → 报告"],"#14725f")
box(579,674,506,110,"Agent Runtime",["模型推理与工具反馈 · 对话与交互","执行计划 → 授权 / 审批 → 受控执行"],"#7351a6")
txt(66,810,"巡检、Agent、审批和执行器均由 Backend 编排",20)
group(1151,379,487,485,"本地执行入口")
box(1173,434,442,115,"CLI / CronJob",["从本地配置解析集群及凭据","CronJob 界定巡检范围与周期"])
box(1173,598,442,115,"巡检与 CLI 问诊",["复用 Go 内核，使用本地执行上下文","输出到终端或配置的文件"])
box(1173,750,442,90,"独立 CLI MCP",["单独启动，提供巡检接口"])
route([(309,294),(309,434)],"HTTP(S)",(329,329))
route([(840,294),(840,347),(1334,347),(1334,434)])
route([(1370,294),(1370,434)])
route([(572,518),(572,552)])
route([(308,636),(308,674)])
route([(832,636),(832,674)])
route([(1395,549),(1395,598)])
group(42,935,1596,140,"外部依赖与持久化")
box(64,983,376,76,"平台数据",["业务库 · 报告 · 对象数据"])
box(451,983,369,76,"模型服务",["巡检可选增强 · Agent 推理"])
box(831,983,391,76,"目标 Kubernetes API",["按入口身份访问 · 集群 RBAC"])
box(1233,983,382,76,"外部 MCP",["Web Agent 按配置接入"])
route([(298,864),(298,983)])
route([(631,864),(631,983)])
route([(985,864),(985,983)])
route([(1394,864),(1394,904),(1099,904),(1099,983)])
route([(1071,864),(1071,884),(1520,884),(1520,983)])
im.save(out/"system.png",optimize=True)
canvas("巡检与诊断管线","从目标范围到可追溯报告     ·     服务实现位于 internal/service/service.go",765)
group(42,156,1596,174,"范围与事实")
group(42,355,1596,175,"证据与诊断")
group(42,554,1596,175,"结论与交付")
rows=[
[("入口与范围",["Web 授权范围 / 本地配置","选择集群、命名空间或对象"]),("资源采集",["资源快照、可用事件与诊断上下文","记录失败、跳过与未覆盖范围"]),("规则评估",["按快照识别异常","生成 Finding 并保留证据引用"])],
[("确定性诊断",["应用诊断规则","生成候选根因与证据链"]),("故障聚合",["按对象与异常组织 Incident","关联合理影响范围"]),("关系与关联",["资源索引与依赖图","结合资源关系关联异常"])],
[("可选模型增强",["以已有 Incident 和证据为输入","合并诊断结果"]),("报告组装",["结论、健康度、证据与处置建议","采集质量影响结果解释"]),("交付",["Web 查看与归档","CLI 输出与本地文件"])]]
for y,row in zip([205,404,603],rows):
    for x,(label,lines) in zip([64,610,1156],row):
        box(x,y,460,105,label,lines,"#14725f")
for y,reverse in [(255,False),(454,True),(653,False)]:
    for a,b in [(524,610),(1070,1156)]:
        route([(b if reverse else a,y),(a if reverse else b,y)])
route([(1386,310),(1386,404)])
route([(294,509),(294,603)])
im.save(out/"inspection.png",optimize=True)

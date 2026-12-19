package web

import (
	"os/exec"
	"strings"
	"testing"
)

// Channels follow the bot: WeCom stays the default and Feishu changes the
// credentials, hints and labels without touching the rest of the editor.
func TestBotChannelsFollowTheSelectedChannel(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
const assert=require('node:assert/strict'),vm=require('node:vm'),fs=require('node:fs');
const ctx={escapeHTML:x=>String(x??'').replace(/[&<>"]/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'})[c]),isPlatformAdmin:()=>false,currentProject:()=>ctx.project,project:{name:'AgentFlow',ownerId:9,members:[]},state:{authRequired:false}};
vm.createContext(ctx);vm.runInContext(fs.readFileSync('app/bots.js','utf8'),ctx);
const run=code=>vm.runInContext(code,ctx);

// Bots saved before channels existed, and unknown values, read as WeCom.
assert.equal(ctx.botChannel({}).name,'企业微信');assert.equal(ctx.botChannel({type:'other'}).name,'企业微信');assert.equal(ctx.botChannel({type:'feishu'}).name,'飞书');

// The channel sits beside the name; the model subline keeps its shape.
const wecom={id:'b1',name:'研发通知',enabled:true,health:'ready',ownerId:1,target:{type:'group',name:'研发群'}};
const feishu={id:'b2',name:'飞书通知',type:'feishu',enabled:true,health:'ready',ownerId:1};
const list=ctx.botListHTML([wecom,feishu]);
assert.match(list,/bot-row-title"><b class="bot-row-name">研发通知<\/b><span class="bot-chip bot-chip-channel">企业微信<\/span>/);
assert.match(list,/bot-row-title"><b class="bot-row-name">飞书通知<\/b><span class="bot-chip bot-chip-channel">飞书<\/span>/);
assert.equal((list.match(/bot-chip-channel/g)||[]).length,2,'every row names its channel');
assert.match(list,/class="bot-row-sub"><\/small>/,"the model subline stays in place even without a model catalog");
assert.equal((list.match(/<small class="bot-row-sub">/g)||[]).length,2);

const guide=ctx.botListHTML([]);
assert.match(guide,/让任务进展抵达企业微信或飞书/);assert.match(guide,/企业微信 Bot ID 或飞书 App ID 与 Secret/);
assert.equal((guide.match(/button primary/g)||[]).length,1,'the guide still holds the only solid button');

run('botUI.step=1');
const fresh=ctx.botCredentialPaneHTML({name:'',botId:'',type:'wecom',enabled:true},true);
assert.match(fresh,/<label>通知通道<select class="select" name="type"><option value="wecom" selected>企业微信<\/option><option value="feishu">飞书<\/option><\/select><\/label>/);
assert.match(fresh,/<label>Bot ID<input[^>]*placeholder="企业微信智能机器人 Bot ID"/);
assert.match(fresh,/<label>Secret<input[^>]*placeholder="填写机器人 Secret"/);
assert.doesNotMatch(fresh,/飞书应用准备|@机器人/);
assert.match(fresh,/执行器与模型/,"the executor/model picker stays as the deploy branch built it");
const newFeishu=ctx.botCredentialPaneHTML({name:'',botId:'',type:'feishu',enabled:true},true);
assert.match(newFeishu,/<option value="wecom">企业微信<\/option><option value="feishu" selected>飞书<\/option>/);
assert.match(newFeishu,/<label>App ID<input[^>]*placeholder="飞书企业自建应用 App ID（cli_ 开头）"/);
assert.match(newFeishu,/<label>App Secret<input[^>]*placeholder="填写应用 App Secret"/);
assert.match(newFeishu,/飞书应用准备：在开放平台创建企业自建应用并开启机器人能力/);
assert.match(newFeishu,/使用长连接接收事件/);assert.match(newFeishu,/接收消息 v2.0/);
assert.match(newFeishu,/群里需要 @机器人；回复不是流式的，处理较久时会先收到一条回执。/);
assert.equal((newFeishu.match(/type="checkbox" role="switch"/g)||[]).length,2,'both switches stay');
assert.equal((newFeishu.match(/button primary/g)||[]).length,1,'one solid button');
// A saved bot shows its channel and cannot switch to another.
const saved=ctx.botCredentialPaneHTML({id:'b2',name:'飞书通知',type:'feishu',botId:'cli_app',enabled:true,secretConfigured:true},true);
assert.match(saved,/<label>通知通道<input class="input" value="飞书" disabled><\/label>/);
assert.doesNotMatch(saved,/<select/,'a saved bot cannot change its channel');
assert.match(saved,/placeholder="已配置 · 留空保留，填写则替换"/);
assert.match(ctx.botCredentialPaneHTML({id:'b1',name:'研发通知',type:'wecom',botId:'w',enabled:true},true),/<label>通知通道<input class="input" value="企业微信" disabled>/);

assert.match(ctx.botTargetPaneHTML({id:'b1',type:'wecom'},true),/请先在企业微信与 Bot 互动，再刷新。/);
const target=ctx.botTargetPaneHTML({id:'b2',type:'feishu'},true);
assert.match(target,/只展示机器人所在的群，以及给机器人发过消息的单聊。[\s\S]*请先在飞书与机器人互动，再刷新。/);
assert.doesNotMatch(target,/企业微信/);

// A different channel is an unsaved credential change.
run('botUI.items=[{id:"b2",name:"飞书通知",type:"feishu",botId:"cli_app",model:"glm-5.3-flash-ioa",enabled:true}]');
const same={id:'b2',name:'飞书通知',type:'feishu',botId:'cli_app',model:'glm-5.3-flash-ioa',enabled:true,interactionEnabled:false};
assert.equal(ctx.botCredentialsDirty(same),false);
assert.equal(ctx.botCredentialsDirty({...same,type:'wecom'}),true);
// A draft without a type compares as WeCom, like the stored record.
run('botUI.items=[{id:"b1",name:"研发通知",botId:"w",model:"glm-5.3-flash-ioa",enabled:true,interactionEnabled:false}]');
assert.equal(ctx.botCredentialsDirty({id:'b1',name:'研发通知',botId:'w',model:'glm-5.3-flash-ioa',enabled:true,interactionEnabled:false}),false);

// The draft keeps the chosen channel for a new bot and never rewrites a saved one.
const control=value=>({value,classList:{remove(){},add(){}},setAttribute(){},removeAttribute(){},focus(){}});
const elements=type=>Object.assign(type?{type:{value:type}}:{},{name:control('草稿'),botId:control('cli_x'),enabled:{checked:true},model:{value:'glm-5.3-flash-ioa'},interactionEnabled:{checked:false},secret:control('s')});
run('botUI.selected={name:"",botId:"",type:"wecom",enabled:true,projectId:"p1"}');
ctx.captureBotDraft({querySelector:sel=>sel==='#botForm'?{elements:elements('feishu')}:null});
assert.equal(run('botUI.selected.type'),'feishu');assert.equal(run('botUI.selected.name'),'草稿');
run('botUI.selected={id:"b2",name:"",type:"feishu",enabled:true}');
ctx.captureBotDraft({querySelector:sel=>sel==='#botForm'?{elements:elements('wecom')}:null});
assert.equal(run('botUI.selected.type'),'feishu','a disabled channel field is not a choice');

// Saving a new Feishu bot posts its channel.
(async()=>{
 let sent=null,toast='';
 ctx.window={AgentFlowAssistantModels:{bindFeaturePicker:()=>Promise.resolve(),concreteModelId:v=>v}};ctx.$=()=>null;ctx.nodeBotCache=new Map();ctx.toast=message=>{toast=message};
 ctx.api=async(url,options)=>{sent={url,body:JSON.parse(options.body)};return {id:'new',name:'飞书通知',type:'feishu',botId:'cli_x',enabled:true,model:'glm-5.3-flash-ioa',interactionEnabled:false,projectId:'p1'}};
 run('botUI.tab="list";botUI.items=[];botUI.revision=0;botUI.projectId="p1";botUI.selected={name:"飞书通知",botId:"cli_x",type:"feishu",enabled:true,model:"glm-5.3-flash-ioa",interactionEnabled:false,projectId:"p1"};state.projectFilter="p1"');
 const form={elements:elements('feishu'),onsubmit:null,querySelector:sel=>sel==='fieldset'?{disabled:false}:null,isConnected:true};
 ctx.bindBotEditor({querySelector:sel=>sel==='#botForm'?form:null,querySelectorAll:()=>[]});
 await form.onsubmit({preventDefault(){}});
 assert.equal(sent.url,'/api/notification-bots');
 assert.equal(sent.body.type,'feishu');assert.equal(sent.body.botId,'cli_x');assert.equal(sent.body.secret,'s');
 assert.equal(run('botUI.items[0].type'),'feishu');
 // An empty credential is reported with the channel's own label.
 sent=null;form.elements.botId.value='';
 await form.onsubmit({preventDefault(){}});
 assert.equal(sent,null);assert.equal(toast,'请填写名称、App ID 和 Secret');
 console.log('BOT_CHANNEL_OK');
})().catch(e=>{console.error(e);process.exit(1)});
`
	out, err := exec.Command(node, "-e", script).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "BOT_CHANNEL_OK") {
		t.Fatalf("bot channels: %v %s", err, out)
	}
}

func TestChannelCopyIsSharedByTheHeadingGuideAndDictionary(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
const assert=require('node:assert/strict'),vm=require('node:vm'),fs=require('node:fs');
const html=fs.readFileSync('index.html','utf8'),view=html.slice(html.indexOf('<section id="botsView"'),html.indexOf('</section>',html.indexOf('<section id="botsView"')));
const description='配置企业微信或飞书的单聊、群聊通知通道，把任务进展发出去；在 SOP 设置或定时任务中选用这些通道。';
assert.ok(view.includes(description),'the heading names both channels');
const i18n={window:{}};vm.createContext(i18n);vm.runInContext(fs.readFileSync('i18n-en.js','utf8'),i18n);const dict=i18n.window.LF_I18N_EN;
assert.equal(dict[description],'Set up WeCom or Feishu direct and group chat channels for task updates, then pick them in SOP settings or scheduled jobs.');
assert.equal(dict['让任务进展抵达企业微信'],undefined,'the old guide title leaves no stale entry behind');
assert.equal(dict['让任务进展抵达企业微信或飞书'],'Get task progress in WeCom or Feishu');
for(const text of ['通知通道','企业微信','飞书','App ID','App Secret','飞书企业自建应用 App ID（cli_ 开头）','填写应用 App Secret','企业微信 Bot ID 或飞书 App ID 与 Secret','请填写名称、App ID 和 Secret','请填写名称和 App ID'])assert.ok(dict[text],text+' has no translation');
// The Feishu setup hint is stored once in bots.js; its translation must match it verbatim.
const bots=fs.readFileSync('app/bots.js','utf8');
const setup=bots.match(/const BOT_FEISHU_SETUP='([^']+)'/)[1];
assert.ok(dict[setup],'the Feishu setup hint has no translation');
assert.match(bots,/BOT_CHANNELS=\{\s*wecom:\{name:'企业微信'[\s\S]*feishu:\{name:'飞书'/);
// WeCom bots stay unlabelled in the narrow SOP menu; Feishu bots are called out.
assert.match(fs.readFileSync('app/notification-editor.js','utf8'),/\$\{b\.type==='feishu'\?'\[飞书\] ':''\}\$\{escapeHTML\(b\.name\)\}/);
// The account link page is shared by both channels.
const bind=fs.readFileSync('bot-bind.js','utf8');
assert.doesNotMatch(bind,/企微/);assert.match(bind,/请回到企业微信或飞书，向 Bot 发送“绑定账号”获取新链接。/);
assert.doesNotMatch(fs.readFileSync('bot-bind.html','utf8'),/企业微信|企微/);
assert.match(fs.readFileSync('app/access.js','utf8'),/\['bots','通道管理','企业微信或飞书的单聊、群聊通知通道'\]/);
assert.match(fs.readFileSync('bots.css','utf8'),/\.bot-row-title\{display:flex;flex-wrap:wrap;align-items:center;gap:2px 6px;min-width:0\}/);
console.log('CHANNEL_COPY_OK');
`
	out, err := exec.Command(node, "-e", script).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "CHANNEL_COPY_OK") {
		t.Fatalf("channel copy: %v %s", err, out)
	}
}

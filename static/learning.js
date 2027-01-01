// The admin shell provides api(), esc(), toast() and $().
const loadLearning = (() => {
  const phases = {in_progress:"进行中",mine:"等我处理",waiting:"等回执",blocked:"阻塞",review:"待验收",done:"完成"};
  const states = {pending:"待审核",live:"已发布",retired:"已停用",rejected:"已驳回"};
  const kinds = {publish:"发布",recall:"召回",check:"检查",blocked:"拦截",accepted:"认可",correction:"纠偏",rollback:"回滚",reject:"驳回",retire:"停用"};
  let data, view="work", selected="", filter="", serial=0;
  const section=()=> $("learn-content");
  const btn=(action,label)=>'<button data-act="'+action+'">'+esc(label)+'</button>';
  const pre=x=>'<pre>'+esc(typeof x==="string"?x:JSON.stringify(x,null,2))+'</pre>';
  const fold=(title,html)=>'<details><summary>'+esc(title)+'</summary>'+html+'</details>';
  const post=body=>api("learning",{method:"POST",headers:{"Content-Type":"application/json"},body:JSON.stringify(body)});
  const options=(labels,key)=>Object.entries(labels).map(([k,v])=>'<option value="'+k+'" '+(k===key?"selected":"")+'>'+v+'</option>').join("");
  const info=e=>toast(e.message);
  const jump=(v,id="",f="")=>{view=v;selected=String(id);filter=f;$("learn-search").value="";draw().catch(info)};
  function report(){
    const r=data.Report;
    return fold("成长报告 · "+r.At.slice(0,10),'<p>召回、检查和人工反馈分别计次。没有事件时不估算成功率。</p>'+
      r.Windows.map(w=>'<p>近 '+w.Days+' 天 · 新发布 '+w.Published+' · 复用任务 '+w.ReusedTasks+' · 证据齐全 '+w.Passed+' / '+w.Checks+' · 认可 '+w.Accepted+' · 纠偏 '+w.Corrections+' · 多次被纠偏的版本 '+w.Recurring+'</p>').join("")+
      (r.Counts.map(x=>esc(x.Month)+" · "+esc(kinds[x.Kind]||x.Kind)+" "+x.Total).join("　")||"暂无记录")+
      "<p>"+r.Advice.map(esc).join("<br>")+"</p>"+btn("sleep","立即整理"));
  }
  async function draw(){
    const n=++serial;
    document.querySelectorAll("#learn-bar [data-view]").forEach(b=>b.classList.toggle("selected",b.dataset.view===view));
    const skills=view==="skills", labels=skills?states:view==="archive"?{...phases,unknown:"归档时未标状态"}:phases;
    const query=$("learn-search").value.trim().toLowerCase();
    const goals=new Map(data.Goals.map(g=>[g.Topic,g]));
    const tasks=[...(data.Active||[]),...(data.Archived||[])].map(t=>{
      const g=goals.get(t.topic_key);
      const phase=t.archived&&!t.status&&g?.Phase==="unknown"?"unknown":t.status==="done"?"done":t.status==="error"?"blocked":g&&phases[g.Phase]&&g.Phase!=="done"?g.Phase:"in_progress";
      return {id:t.topic_key,title:t.title,phase,next:g?.Next||"",time:t.updated_at,archived:t.archived,latest:t.latest};
    }).sort((a,b)=>b.time.localeCompare(a.time));
    const list=(skills?data.Versions.map(v=>({id:String(v.ID),title:v.Spec.Name,phase:v.State,time:v.Created,v})):
      tasks.filter(t=>(t.archived||t.phase==="done")===(view==="archive")))
      .filter(x=>(!filter||x.phase===filter)&&JSON.stringify(x).toLowerCase().includes(query));
    const item=list.find(x=>x.id===selected)||list[0];
    selected=item?.id||"";
    section().innerHTML=(skills?'<div class="card">'+report()+'</div>':"")+
      '<div class="split"><aside class="card"><div class="row"><select id="learn-filter"><option value="">全部状态</option>'+options(labels,filter)+'</select>共 '+list.length+' 项</div><div class="stack">'+
      list.map(x=>'<button data-key="'+esc(x.id)+'" class="'+(x===item?"selected":"")+'">'+esc(x.title)+'<small>'+esc(x.archived&&x.phase==="in_progress"?"归档时进行中":labels[x.phase])+' · '+esc(x.time.slice(0,10))+(skills?" · #"+x.id:"")+'</small>'+ (x.next?'<small>'+esc(x.next)+'</small>':"")+'</button>').join("")+
      '</div></aside><article class="card" id="learn-reader">'+(item?"正在读取…":skills?"暂无匹配能力。可从工作台或档案馆的任务提炼。":"暂无匹配任务")+'</article></div>';
    $("learn-filter").onchange=e=>{filter=e.target.value;draw().catch(info)};
    if(!item)return;
    const detail=await api("learning?"+(skills?"version":"topic")+"="+encodeURIComponent(item.id));
    if(n!==serial)return;
    const reader=$("learn-reader");
    reader.innerHTML="<h2>"+esc(item.title)+"</h2>"+(skills?ability(item.v,detail):task(item,detail));
    reader.onclick=e=>act(e,item).catch(info);
    const form=$("learn-fields");
    form.oninput=()=>{
      const spec=JSON.parse($("learn-spec").value);
      for(const el of form.querySelectorAll("[name]")){
        spec[el.name]=el.dataset.list?el.value.split(/[,，]/).map(x=>x.trim()).filter(Boolean):el.value.trim();
      }
      if($("learn-hit")){
        const example=$("learn-hit").value.trim();
        spec.Cases=[{Text:example,Evidence:spec.Require,Want:"pass"},{Text:$("learn-miss").value.trim(),Want:"skip"}];
        if(spec.Require.length)spec.Cases.push({Text:example,Evidence:[],Want:"missing"});
      }
      $("learn-spec").value=JSON.stringify(spec,null,2);
    };
  }
  const link=(id,title)=>'<button data-link="'+esc(id)+'">'+esc(title)+'</button>';
  function task(t,d){
    return '<div class="row">'+(t.archived?btn("restore","恢复主题"):'<select id="learn-phase">'+options(phases,t.phase)+'</select><input id="learn-next" maxlength="800" placeholder="下一步或等待原因" value="'+esc(t.next)+'">'+btn("track","保存进度")+btn("archive","归档"))+'</div>'+
      '<div class="row">'+data.Versions.filter(v=>v.Topics.includes(t.id)).map(v=>link(v.ID,v.Spec.Name+" #"+v.ID)).join("")+'</div>'+
      editor({Name:"",Kind:"经验",Scope:t.id,Lesson:"",Method:"",When:[],Except:[],Require:[],Deny:[],Cases:[{Text:"",Evidence:[],Want:"pass"},{Text:"",Evidence:[],Want:"skip"}]},t.id)+
      pre(d.Body)+fold("关联消息与执行记录",pre(d.Messages)+pre(d.Records||[]));
  }
  function editor(spec,topic){
    const fields=[["Name","能力名称"],["Scope","适用主题（* 代表全局）"],["Lesson","学到的教训"],["Method","下次怎么做"],["When","触发词",1],["Except","排除词",1],["Require","所需证据",1],["Deny","禁用工具名",1]];
    const form='<div id="learn-fields" class="grid"><label class="field">类型<select name="Kind">'+options({"经验":"经验","技巧":"技巧","规则":"规则","方法":"方法"},spec.Kind)+'</select></label>'+
      fields.map(([k,label,list])=>'<label class="field">'+label+'<input name="'+k+'" '+(list?'data-list="1" placeholder="多个值用逗号分隔"':'')+' value="'+esc(list?(spec[k]||[]).join(","):spec[k])+'"></label>').join("")+
      (spec.Name?"":'<label class="field">适用示例<input id="learn-hit"></label><label class="field">不适用示例<input id="learn-miss"></label>')+'</div>';
    return fold("提炼或改进能力",'<p>默认限本主题。触发词和排除词均按任一匹配。请核对案例和范围再提交。</p><label>来源主题 <input id="learn-source" value="'+esc(topic)+'"></label>'+form+fold("高级 · 编辑程序和案例",'<textarea id="learn-spec">'+esc(JSON.stringify(spec,null,2))+'</textarea>')+'<div class="row">'+btn("propose","校验并提案")+'</div>');
  }
  function ability(v,d){
    const p=v.Spec, events=data.Events.filter(x=>x.Version===v.ID);
    return '<p>'+esc(p.Kind)+" · "+esc(states[v.State])+" #"+v.ID+" · 范围 "+esc(p.Scope)+"</p><b>学到什么</b><p>"+esc(p.Lesson)+"</p><b>下次怎么做</b><p>"+esc(p.Method)+'</p>'+
      pre("触发条件　"+p.When.join(" / ")+"\n例外　"+(p.Except||[]).join(" / ")+"\n需要证据　"+(p.Require||[]).join(" / ")+"\n禁止工具　"+(p.Deny||[]).join(" / "))+
      fold("回放案例与程序",pre(p))+'<div class="row"><input id="learn-text" placeholder="模拟任务"><input id="learn-evidence" placeholder="证据名，逗号分隔">'+btn("replay","模拟检查")+'<select id="learn-want"><option value="pass">应通过</option><option value="skip">不适用</option><option value="missing">应缺证据</option></select>'+btn("sample","保存独立案例")+'</div><output id="learn-result"></output>'+
      '<div class="row">'+(v.State==="pending"?btn("publish","审核发布")+btn("reject","驳回"):v.State==="retired"?btn("rollback","恢复此版本"):v.State==="live"?btn("retire","停用")+btn("accepted","记录认可")+btn("correction","记录纠偏"):"")+'</div>'+
      fold("独立回归案例",data.Samples.filter(x=>x.Name===p.Name).map(x=>pre(x.Case)+esc(x.Reason)+' <button data-remove="'+x.ID+'">移除案例</button>').join("")||"没有独立案例")+
      editor(p,v.Topics[0])+fold("历史版本",data.Versions.filter(x=>x.Spec.Name===p.Name).map(x=>link(x.ID,"#"+x.ID+" "+states[x.State])).join(" "))+
      fold("来源快照 · "+d.Sources.length,d.Sources.map(x=>link(x.Topic,x.Topic+" · "+x.Created)+pre(x.Body)).join(""))+
      fold("活动记录（全库最近 300 条内）",events.map(x=>pre([x.Created,kinds[x.Kind],x.Task,x.Detail].join(" "))).join(""));
  }
  async function act(e,item){
    const el=e.target.closest("button");if(!el)return;
    if(el.dataset.remove){
      if(confirm("确定移除此回归案例？")){await post({Action:"unsample",ID:Number(el.dataset.remove)});await load()}
      return;
    }
    if(el.dataset.link){
      const id=el.dataset.link;
      if(!item.v||el.closest("details")?.querySelector("summary").textContent==="历史版本")return jump("skills",id);
      return jump((data.Active||[]).some(t=>t.topic_key===id&&t.status!=="done")?"work":"archive",id);
    }
    const a=el.dataset.act;if(!a)return;
    const body={Action:a,ID:item.v?.ID||0,Topic:item.v?"":item.id};
    if(a==="track"){body.Phase=$("learn-phase").value;body.Next=$("learn-next").value}
    if(a==="propose"){
      body.Spec=JSON.parse($("learn-spec").value);body.Topic=$("learn-source").value;
      body.ID=data.Versions.find(x=>x.State==="live"&&x.Spec.Name===body.Spec.Name)?.ID||0;
    }
    if(a==="sample"){
      body.Detail=prompt("输入历史任务编号及预期依据，案例将在发布前独立回放");if(!body.Detail)return;
      body.Case={Text:$("learn-text").value,Evidence:$("learn-evidence").value.split(/[,，]/).map(x=>x.trim()).filter(Boolean),Want:$("learn-want").value};
    }
    if(a==="replay"){
      const r=await post({...body,Spec:item.v.Spec,Case:{Text:$("learn-text").value,Evidence:$("learn-evidence").value.split(/[,，]/).map(x=>x.trim())}});
      $("learn-result").textContent=({pass:"证据齐全",skip:"不适用",missing:"缺少证据"})[r.Result.Status]+" "+(r.Result.Missing||[]).join("、");return;
    }
    if(["accepted","correction"].includes(a)){body.Detail=prompt("请输入具体依据或纠偏原因");if(!body.Detail)return;body.Task=prompt("关联任务编号（可选）")||""}
    if(["rollback","publish","retire","reject","archive"].includes(a)&&!confirm("确认"+el.textContent+"「"+item.title+"」？"+(a==="rollback"?"将替换现行版本，可能恢复旧规则。":"")))return;
    const result=await post(body);
    if(a==="propose"){view="skills";selected=String(result.ID); filter="";$("learn-search").value=""}
    if(a==="archive"||body.Phase==="done"){view="archive";filter=""}
    if(a==="restore"||a==="track"&&body.Phase!=="done"){view=item.phase==="done"&&a==="restore"?"archive":"work";filter=""}
    await load();
  }
  async function load(){
    try{
      data=await api("learning");
      $("learn-bar").onclick=e=>{if(e.target.dataset.view)jump(e.target.dataset.view)};
      $("learn-refresh").onclick=load;
      $("learn-search").oninput=()=>draw().catch(info);
      section().onclick=e=>{
        const b=e.target.closest("[data-key]");
        if(b){selected=b.dataset.key;draw().catch(info)}
        if(e.target.dataset.act==="sleep")post({Action:"sleep"}).then(load).catch(info);
      };
      await draw();
    }catch(e){section().textContent=e.message}
  }
  return load;
})();

// Eridian playground: eight simulated experiments. Sample data only; nothing
// is requested from a server.
// The drawings are built from the shared parts in assets/world.js (see
// site/README.md, "Design system"). Each one is redrawn from its experiment's
// state and says the same thing in its text alternative; the experiment's own
// logic does not depend on it. Wide screens get a wider drawing.
var EridianPlay=(function(){
var W=window.EridianWorld,mq=window.matchMedia?window.matchMedia('(max-width:720px)'):null,fns=[];
function again(){fns.forEach(function(f){f()})}
if(mq){if(mq.addEventListener)mq.addEventListener('change',again);else if(mq.addListener)mq.addListener(again)}
return{W:W,
wide:function(){return !(mq&&mq.matches)},
onresize:function(f){fns.push(f)},
set:function(svg,w,h,html,label){svg.setAttribute('viewBox','0 0 '+w+' '+h);svg.innerHTML=html;svg.setAttribute('aria-label',label)},
at:function(x,y,inner,flip,s){return '<g transform="translate('+x+' '+y+')'+(s?' scale('+s+')':'')+'">'+(flip?'<g transform="scale(-1 1)">'+inner+'</g>':inner)+'</g>'},
lane:function(cls,x1,y1,x2,y2){return '<path class="'+cls+'" d="M'+x1+' '+y1+'L'+x2+' '+y2+'"/>'}};
})();
// ---- routes ----
(function(){
var root=document.getElementById('pg-routes');if(!root)return;
function $(id){return document.getElementById(id)}
var EDGES=[
{id:'node_ams',code:'AMS',cap:400,rate:240,fl:9},
{id:'node_fra',code:'FRA',cap:200,rate:60,fl:6},
{id:'node_lhr',code:'LHR',cap:100,rate:45,fl:2},
{id:'node_par',code:'PAR',cap:100,rate:20,fl:5}];
var FILES=['img/hero.jpg','css/site.css','js/app.js','video/intro.mp4'];
var BURSTS={mixed:[0,1,2,0,3,1,0,2,1,3,0,2],hot:[3,3,3,3,3,3,3,3,3,3,3,3]};
var STRATS=[
{n:'Least utilization',api:'least_utilization',c:'#234deb',low:true,rule:'Lowest send rate &divide; capacity wins. The lookup learns each rate from a status probe every 5 s, so the picture does not move inside this burst. Shortest bar wins.'},
{n:'Least connections',api:'least_connections',c:'#112948',low:true,rule:'Fewest requests in flight wins: the last report from the edge plus redirects this lookup sent since. A tie goes to the lower utilization. Shortest bar wins.'},
{n:'Weighted round robin',api:'weighted_round_robin',c:'#c2410c',low:false,rule:'Every edge gains its weight (capacity in MiB/s). The largest counter wins, then pays the total of all weights. Longest bar wins.'},
{n:'Consistent hash',api:'consistent_hash',c:'#0a7d6c',low:false,rule:'Rendezvous hash of file path + edge. The highest score wins, so one file keeps going to the same edge while it is available. Longest bar wins.'}];
var step=0,off={},timer=null,runs=[],hashMemo={};

/* SHA-256, first 8 bytes as hex (rendezvous score) */
var H0=[],K=[];(function(){var c=0,p=2,i,ok;for(;c<64;p++){ok=true;for(i=2;i*i<=p;i++)if(p%i===0){ok=false;break}
if(ok){if(c<8)H0[c]=(Math.pow(p,.5)*4294967296)|0;K[c++]=(Math.pow(p,1/3)*4294967296)|0}}})();
function rr(x,n){return(x>>>n)|(x<<(32-n))}
function hx(x){return('00000000'+(x>>>0).toString(16)).slice(-8)}
function sha(str){var b=[],i,o,l,h=H0.slice();for(i=0;i<str.length;i++)b.push(str.charCodeAt(i)&255);l=b.length*8;b.push(128);
while(b.length%64!==56)b.push(0);b.push(0,0,0,0,(l>>>24)&255,(l>>>16)&255,(l>>>8)&255,l&255);
for(o=0;o<b.length;o+=64){var w=[],A=h[0],B=h[1],C=h[2],D=h[3],E=h[4],F=h[5],G=h[6],I=h[7];
for(i=0;i<16;i++)w[i]=(b[o+4*i]<<24)|(b[o+4*i+1]<<16)|(b[o+4*i+2]<<8)|b[o+4*i+3];
for(i=16;i<64;i++){var a=w[i-15],e=w[i-2];w[i]=(w[i-16]+(rr(a,7)^rr(a,18)^(a>>>3))+w[i-7]+(rr(e,17)^rr(e,19)^(e>>>10)))|0}
for(i=0;i<64;i++){var t1=(I+(rr(E,6)^rr(E,11)^rr(E,25))+((E&F)^(~E&G))+K[i]+w[i])|0,t2=((rr(A,2)^rr(A,13)^rr(A,22))+((A&B)^(A&C)^(B&C)))|0;
I=G;G=F;F=E;E=(D+t1)|0;D=C;C=B;B=A;A=(t1+t2)|0}
h[0]=(h[0]+A)|0;h[1]=(h[1]+B)|0;h[2]=(h[2]+C)|0;h[3]=(h[3]+D)|0;h[4]=(h[4]+E)|0;h[5]=(h[5]+F)|0;h[6]=(h[6]+G)|0;h[7]=(h[7]+I)|0}
return hx(h[0])+hx(h[1])}
function score(key,node){var k=key+'\x00'+node;return hashMemo[k]||(hashMemo[k]=sha(k))}

function burst(){return BURSTS[$('pgr-burst').value]||BURSTS.mixed}
function still(){return document.body.classList.contains('pg-still')||(window.matchMedia&&window.matchMedia('(prefers-reduced-motion: reduce)').matches)}
function pct(x){return Math.round(x*100)+'%'}

/* Replays the whole burst under each strategy; mirrors internal/routing/pick.go */
function compute(){
var cands=EDGES.filter(function(e){return!off[e.id]}),reqs=burst();
runs=STRATS.map(function(s,si){
var sent={},cur={},out=[];cands.forEach(function(e){sent[e.id]=0;cur[e.id]=0});
reqs.forEach(function(f){
var best=null,rows,total=0;
rows=cands.map(function(e){var u=e.rate/e.cap,c=e.fl+sent[e.id],r={e:e,u:u,c:c};
if(si===0){r.v=u;r.t=pct(u)+' of capacity ('+e.rate+' of '+e.cap+' MiB/s)'}
else if(si===1){r.v=c;r.t=e.fl+' reported + '+sent[e.id]+' sent = '+c+' in flight'}
else if(si===2){total+=e.cap;cur[e.id]+=e.cap;r.v=cur[e.id];r.t=(cur[e.id]-e.cap)+' + '+e.cap+' = '+cur[e.id]}
else{r.h=score(FILES[f],e.id);r.v=parseInt(r.h.slice(0,4),16)/65535;r.t='0x'+r.h}
return r});
rows.forEach(function(r){var b=best;
if(!b){best=r;return}
if(si===0){if(r.u<b.u||(r.u===b.u&&r.c<b.c))best=r}
else if(si===1){if(r.c<b.c||(r.c===b.c&&r.u<b.u))best=r}
else if(si===2){if(r.v>b.v)best=r}
else if(r.h>b.h)best=r});
if(si===2){cur[best.e.id]-=total;best.t+=', then pays '+total}
sent[best.e.id]++;
var mx=0;rows.forEach(function(r){if(r.v>mx)mx=r.v});
rows.forEach(function(r){r.w=si===0?Math.min(1,r.v):si===3?r.v:(mx>0?Math.max(0,r.v)/mx:0)});
out.push({file:f,pick:best.e.id,rows:rows})});
return out})}

function tally(si){var t={},i;EDGES.forEach(function(e){t[e.id]=0});for(i=0;i<step;i++)t[runs[si][i].pick]++;return t}
function busiest(si){var t=tally(si),b=null;EDGES.forEach(function(e){if(!off[e.id]&&(!b||t[e.id]>t[b.id]))b=e});return{e:b,n:t[b.id]}}
function letter(f){return'ABCD'.charAt(f)}

function drawEdges(){
var box=$('pgr-edges');
if(!box.firstChild){EDGES.forEach(function(e){var b=document.createElement('button');b.type='button';b.className='pgr-edge';b.setAttribute('data-id',e.id);
b.innerHTML='<b>'+e.code+'</b><span>'+e.cap+' MiB/s</span><span>'+pct(e.rate/e.cap)+' used</span><span>'+e.fl+' in flight</span><span class="pgr-st"></span>';
b.addEventListener('click',function(){toggle(e)});box.appendChild(b)})}
Array.prototype.forEach.call(box.children,function(b,i){var e=EDGES[i],on=!off[e.id];
b.setAttribute('aria-pressed',on?'true':'false');b.lastChild.textContent=on?'serving':'draining';
b.setAttribute('aria-label',e.code+' edge, capacity '+e.cap+' MiB per second, '+pct(e.rate/e.cap)+' used, '+e.fl+' in flight, '+(on?'serving':'draining, gets no traffic'))})}

function drawRows(){
var focus=+$('pgr-focus').value,html='',n=burst().length;
STRATS.forEach(function(s,si){var b=busiest(si),cells='';
EDGES.forEach(function(e){var dots='',i,r,hit=step>0&&runs[si][step-1].pick===e.id;
for(i=0;i<step;i++){r=runs[si][i];if(r.pick===e.id)dots+='<span class="pgr-dot'+(i===step-1?' pgr-new':'')+'">'+letter(r.file)+'</span>'}
cells+='<div class="pgr-cell'+(hit?' pgr-hit':'')+(off[e.id]?' pgr-out':'')+'">'+dots+'</div>'});
html+='<div class="pgr-row'+(si===focus?' pgr-on':'')+'" style="--pgr-c:'+s.c+'"><div class="pgr-rl"><span class="pgr-name"><i></i>'+s.n+'</span><span class="pgr-tally">'+(step?'busiest '+b.e.code+' '+b.n+'/'+step:'0/'+n)+'</span></div><div class="pgr-cols pgr-track">'+cells+'</div></div>'});
$('pgr-rows').innerHTML=html}

function drawWhy(){
var si=+$('pgr-focus').value,s=STRATS[si],n=burst().length,html='';
$('pgr-rule').innerHTML='<b style="font:bold 12px/1.4 var(--pgr-mono)">'+s.api+'</b><br>'+s.rule;
if(!step){$('pgr-req').textContent='No request sent yet.';$('pgr-scores').innerHTML='';return}
var r=runs[si][step-1];
$('pgr-req').textContent='Request '+step+' of '+n+', file '+letter(r.file)+': '+FILES[r.file];
r.rows.forEach(function(x){html+='<li class="pgr-sc'+(x.e.id===r.pick?' pgr-win':'')+'"><b>'+x.e.code+'</b><span class="pgr-bar"><i style="width:'+Math.max(2,Math.round(x.w*100))+'%"></i></span><span class="pgr-val">'+x.t+'</span></li>'});
EDGES.forEach(function(e){if(off[e.id])html+='<li class="pgr-sc"><b>'+e.code+'</b><span class="pgr-val" style="grid-column:2">draining, not a candidate</span></li>'});
$('pgr-scores').innerHTML=html}

function code(id){for(var i=0;i<EDGES.length;i++)if(EDGES[i].id===id)return EDGES[i].code;return''}
function drawStatus(msg){
var n=burst().length,t;
if(msg)t=msg;
else if(!step)t='Ready: '+n+' requests waiting at the lookup. Each one is answered with a redirect to one eligible edge.';
else if(step<n)t='Request '+step+' of '+n+', '+FILES[runs[0][step-1].file]+': '+STRATS.map(function(s,si){return s.n.toLowerCase()+' to '+code(runs[si][step-1].pick)}).join(', ')+'.';
else t='Same '+n+' requests, four different splits. Busiest edge: '+STRATS.map(function(s,si){var b=busiest(si);return s.n.toLowerCase()+' '+b.e.code+' '+b.n+' of '+n}).join('; ')+'.';
$('pgr-status').textContent=t}

// Drawing: the lookup and the four edge islands, for the strategy chosen
// under "Why this edge?". The flag marks the edge that got the latest request.
function drawScene(){
var P=EridianPlay,W=P.W,svg=$('pgr-scene');if(!W||!svg)return;
var si=+$('pgr-focus').value,n=burst().length,t=tally(si),last=step?runs[si][step-1].pick:'',wide=P.wide();
var w=wide?520:380,h=244,lx=w/2,ly=54,gap=wide?124:92,x0=lx-gap*1.5,s=W.waves(8,16,w-30,h-40,wide?9:6,5),top='',said=[];
EDGES.forEach(function(e,i){var x=x0+i*gap,y=i%2?180:170,on=!off[e.id];
s+=P.lane(!on?'w-route-off':e.id===last?'w-route':'w-lane',lx,ly+16,x,y-18);
top+=W.server(x,y,{lit:on,flag:e.id===last,copy:true,look:i})+W.label(x,y+41,e.code,'',e.id===last?'w-on':on?'':'w-quiet','middle',on?t[e.id]+' sent':'draining');
said.push(e.code+(on?' serving, '+t[e.id]+' sent':' draining'))});
s+=W.island(lx,ly,30)+W.signpost(lx,ly+5)+W.label(lx+40,ly-4,'LOOKUP','','','start',(n-step)+' waiting')+top;
P.set(svg,w,h,s,'The lookup and four edge islands under '+STRATS[si].n.toLowerCase()+'. '+said.join('; ')+'.'+(last?' The latest request went to '+code(last)+', which flies the flag.':' No request sent yet.'))}

function draw(msg){
var n=burst().length,done=step>=n;
root.classList.toggle('pgr-still',still());
$('pgr-next').setAttribute('aria-disabled',done?'true':'false');
$('pgr-all').setAttribute('aria-disabled',done?'true':'false');
drawEdges();drawRows();drawWhy();drawStatus(msg);drawScene()}

function stop(){if(timer){clearInterval(timer);timer=null}}
function toggle(e){
var on=EDGES.filter(function(x){return!off[x.id]});
if(!off[e.id]&&on.length<2){drawStatus('Keep at least one edge serving: with no eligible edge the lookup has nowhere to send a request.');return}
off[e.id]=!off[e.id];compute();
draw(step?(e.code+(off[e.id]?' is draining and no longer a candidate. ':' is serving again. ')+'The first '+step+' request'+(step>1?'s were':' was')+' replayed'+(off[e.id]?' without it.':' with it.')):null)}
$('pgr-next').addEventListener('click',function(){stop();if(step<burst().length){step++;draw()}});
$('pgr-all').addEventListener('click',function(){
var n=burst().length;stop();if(step>=n)return;
if(still()){step=n;draw();return}
step++;draw();
timer=setInterval(function(){if(step>=n||root.offsetParent===null){stop();return}step++;draw();if(step>=n)stop()},380)});
$('pgr-reset').addEventListener('click',function(){stop();step=0;off={};$('pgr-burst').value='mixed';$('pgr-focus').value='0';compute();draw()});
$('pgr-burst').addEventListener('change',function(){stop();step=0;compute();draw()});
$('pgr-focus').addEventListener('change',function(){drawRows();drawWhy();drawScene()});
EridianPlay.onresize(drawScene);
compute();draw();
})();

// ---- outage ----
(function(){
var pgoRoot=document.getElementById('pg-outage');
if(!pgoRoot||pgoRoot.getAttribute('data-pgo-ready'))return;
pgoRoot.setAttribute('data-pgo-ready','1');
var pgoUp={sfo:true,lax:true},pgoRaf=0;
var pgoUrl='https://files.example.net/atlas.jpg';
function pgoQ(sel){return pgoRoot.querySelector(sel);}
function pgoStill(){
return document.body.classList.contains('pg-still')||!!(window.matchMedia&&window.matchMedia('(prefers-reduced-motion: reduce)').matches);
}
function pgoRoute(){return pgoUp.sfo?'sfo':pgoUp.lax?'lax':'none';}
function pgoDraw(pop){
var route=pgoRoute();
pgoRoot.setAttribute('data-pgo-route',route);
['sfo','lax'].forEach(function(key){
pgoRoot.setAttribute('data-pgo-'+key,pgoUp[key]?'up':'down');
pgoQ('[data-pgo-switch="'+key+'"]').setAttribute('aria-checked',String(pgoUp[key]));
pgoQ('#pgo-s-'+key).textContent=pgoUp[key]?'Online':'Down';
pgoQ('#pgo-m-'+key).textContent=!pgoUp[key]?'DOWN':route===key?'SERVING':'STANDBY';
});
pgoQ('#pgo-pill').textContent=route==='none'?'503':'307';
var html;
if(route==='none'){
html='<p class="pgo-code">503 Service Unavailable</p><p class="pgo-via">No site left on the route</p>'+
'<ul class="pgo-wire"><li>GET '+pgoUrl+'</li><li><b>503</b> Retry-After: 5</li><li>no edge holding this file is available</li></ul>'+
'<p class="pgo-why"><strong>One fallback is the limit.</strong> SEA is healthy, but this zone names only LAX and the lookup never tries a third site. Bring either site back to recover.</p>';
}else{
var edge=route+'1.cdn.example.net',why;
if(route==='lax')why='<strong>Fallback took over.</strong> No SFO edge is healthy, so the lookup redirects to the one fallback site the zone names. The visitor still asks for the same URL.';
else if(pgoUp.lax)why='<strong>Local site first.</strong> The lookup redirects to a healthy SFO edge that holds the file. LAX stands by and gets no traffic.';
else why='<strong>Visitors notice nothing.</strong> SFO still answers. But the fallback is gone, so losing SFO now means 503.';
html='<p class="pgo-code">307 &#8594; 200 OK</p><p class="pgo-via">Served by '+(route==='sfo'?'SFO &#183; primary':'LAX &#183; fallback')+'</p>'+
'<ul class="pgo-wire"><li>GET '+pgoUrl+'</li><li><b>307</b> Location: https://'+edge+'/atlas.jpg</li><li><b>200</b> atlas.jpg from '+route+'1</li></ul>'+
'<p class="pgo-why">'+why+'</p>';
}
var box=pgoQ('#pgo-result');
box.innerHTML=html;
box.classList.remove('pgo-pop');
if(pop&&!pgoStill()){void box.offsetWidth;box.classList.add('pgo-pop');}
// Drawing: lit windows are a site that is online, the flag is the site that
// serves, and the route in use is the solid line.
var P=EridianPlay,W=P.W,isles=pgoQ('#pgo-isles');
if(W&&isles){
if(!pgoQ('#pgo-sea').firstChild)pgoQ('#pgo-sea').innerHTML=W.waves(10,20,360,250,8,11);
pgoQ('#pgo-base').innerHTML='<g'+(route==='none'?'':' class="w-hello"')+'>'+P.at(40,132,W.visitor())+'</g>'+W.island(140,122,30)+W.signpost(140,127);
isles.innerHTML=W.server(318,56,{lit:pgoUp.sfo,flag:route==='sfo',copy:true,look:0})+W.server(318,176,{lit:pgoUp.lax,flag:route==='lax',copy:true,look:1})+W.server(208,252,{lit:true,dim:true,look:2});
pgoQ('#pgo-scene').setAttribute('aria-label','A visitor on a raft reaches the lookup, which has a route to the SFO island, the primary site, and one to the LAX island, the one fallback site. SEA is a third island with no route. SFO is '+(pgoUp.sfo?(route==='sfo'?'online and serving':'online'):'down, its windows dark')+'; LAX is '+(pgoUp.lax?(route==='lax'?'online and serving':'online, standing by'):'down, its windows dark')+'. The lookup answers '+(route==='none'?'503':'307')+'.');
}
}
function pgoRun(){
var dot=pgoQ('#pgo-dot');
if(pgoRaf){cancelAnimationFrame(pgoRaf);pgoRaf=0;}
dot.setAttribute('opacity','0');
if(pgoStill()||!window.requestAnimationFrame)return;
var route=pgoRoute(),trunk=pgoQ('#pgo-p-trunk');
var legs=route==='none'?[[trunk,false],[trunk,true]]:[[trunk,false],[pgoQ('#pgo-p-'+route),false]];
var lens;
try{lens=[legs[0][0].getTotalLength(),legs[1][0].getTotalLength()];}catch(err){return;}
if(!lens[0]||!lens[1])return;
var total=lens[0]+lens[1],dur=1300,start=null;
function step(now){
if(start===null)start=now;
var k=Math.min(1,(now-start)/dur),d=k*total,i=d<=lens[0]?0:1,along=i?d-lens[0]:d;
if(legs[i][1])along=lens[i]-along;
var p;
try{p=legs[i][0].getPointAtLength(along);}catch(err){dot.setAttribute('opacity','0');pgoRaf=0;return;}
dot.setAttribute('cx',p.x);dot.setAttribute('cy',p.y);dot.setAttribute('opacity','1');
if(k<1){pgoRaf=requestAnimationFrame(step);}else{pgoRaf=0;dot.setAttribute('opacity','0');}
}
pgoRaf=requestAnimationFrame(step);
}
pgoRoot.addEventListener('click',function(event){
var btn=event.target.closest?event.target.closest('button'):null;
if(!btn||!pgoRoot.contains(btn))return;
var key=btn.getAttribute('data-pgo-switch'),act=btn.getAttribute('data-pgo-act');
if(key){pgoUp[key]=!pgoUp[key];pgoDraw(true);pgoRun();}
else if(act==='send'){pgoDraw(true);pgoRun();}
else if(act==='reset'){pgoUp.sfo=true;pgoUp.lax=true;pgoDraw(false);pgoRun();}
});
pgoDraw(false);
})();

// ---- conflict ----
(function(){
var root=document.getElementById('pg-conflict');
if(!root)return;
function $(s){return root.querySelector(s)}
var IDS=['osl','lis'],NAME={osl:'osl-01',lis:'lis-02'},MAIN='fares.csv',KEEP=5;
var REASON={replaced:'Replaced',deleted:'Deleted',restored:'Replaced by restore'};
var S;
function still(){return document.body.classList.contains('pg-still')||(window.matchMedia&&matchMedia('(prefers-reduced-motion: reduce)').matches)}
function other(id){return id==='osl'?'lis':'osl'}
function cv(v){return {osl:v.osl||0,lis:v.lis||0}}
function cf(f){return {content:f.content,hash:f.hash,mtime:f.mtime,vec:cv(f.vec),deleted:f.deleted}}
function hash(s){var h=2166136261;for(var i=0;i<s.length;i++){h^=s.charCodeAt(i);h=Math.imul(h,16777619)}return ('0000000'+(h>>>0).toString(16)).slice(-8)}
function p2(n){return (n<10?'0':'')+n}
function clock(ms){var d=new Date(ms);return p2(d.getUTCHours())+':'+p2(d.getUTCMinutes())+':'+p2(d.getUTCSeconds())}
function cname(p,ms,h){var d=new Date(ms),i=p.lastIndexOf('.');return p.slice(0,i)+'.conflict-'+d.getUTCFullYear()+p2(d.getUTCMonth()+1)+p2(d.getUTCDate())+'-'+clock(ms).replace(/:/g,'')+'-'+h+p.slice(i)}
var E=String.fromCharCode(8364),DOT=' '+String.fromCharCode(183)+' ';
function short(p){return p===MAIN?p:'conflict copy '+String.fromCharCode(8230)+p.slice(-12)}
function cmp(a,b){var le=true,ge=true;IDS.forEach(function(k){var x=a[k]||0,y=b[k]||0;if(x<y)ge=false;if(x>y)le=false});return le&&ge?0:le?-1:ge?1:2}
function same(a,b){return a.deleted||b.deleted?a.deleted===b.deleted:a.hash===b.hash}
function beats(a,b){if(a.deleted!==b.deleted)return !a.deleted;if(a.mtime!==b.mtime)return a.mtime>b.mtime;return a.hash>b.hash}
function init(){
S={clock:Date.UTC(2026,3,12,9,14,0),ctr:{osl:1,lis:0},files:{osl:{},lis:{}},retained:[],conflict:null,rid:0,flash:{},resolved:false};
var f={content:E+'2.40',hash:hash(E+'2.40'),mtime:S.clock,vec:{osl:1,lis:0},deleted:false};
S.files.osl[MAIN]=cf(f);S.files.lis[MAIN]=cf(f);
}
function retain(id,p,f,reason){
S.retained.unshift({id:'v'+(++S.rid),node:id,path:p,content:f.content,hash:f.hash,reason:reason,at:S.clock});
var n=0;S.retained=S.retained.filter(function(v){return v.node!==id||v.path!==p||++n<=KEEP});
}
// A content change on one server: bumps that server's own counter.
function setFile(id,p,content,mtime){
var old=S.files[id][p],vec=old?cv(old.vec):{osl:0,lis:0};
vec[id]=++S.ctr[id];
S.files[id][p]={content:content,hash:content===null?'':hash(content),mtime:mtime,vec:vec,deleted:content===null};
S.flash[id+'|'+p]=1;
}
function put(id,p,content,reason){
var old=S.files[id][p];
S.clock+=37000;
if(reason&&old&&!old.deleted)retain(id,p,old,reason);
setFile(id,p,content,S.clock);
}
function take(dst,src,p){
var d=S.files[dst][p],s=S.files[src][p];
if(d&&!d.deleted)retain(dst,p,d,s.deleted?'deleted':'replaced');
S.files[dst][p]=cf(s);S.flash[dst+'|'+p]=1;
}
function pass(out){
var seen={};
IDS.forEach(function(id){Object.keys(S.files[id]).forEach(function(p){seen[p]=1})});
Object.keys(seen).forEach(function(p){
var a=S.files.osl[p],b=S.files.lis[p];
if(!a||!b){var dst=a?'lis':'osl';S.files[dst][p]=cf(a||b);S.flash[dst+'|'+p]=1;return}
var c=cmp(a.vec,b.vec);
if(c===0)return;
if(c===-1){take('osl','lis',p);if(p===MAIN)out.took={dst:'osl',del:b.deleted};return}
if(c===1){take('lis','osl',p);if(p===MAIN)out.took={dst:'lis',del:a.deleted};return}
if(same(a,b)){IDS.forEach(function(k){a.vec[k]=b.vec[k]=Math.max(a.vec[k],b.vec[k])});out.merged=true;return}
var w=beats(a,b)?'osl':'lis',l=other(w),W=S.files[w][p],L=S.files[l][p];
if(L.deleted){S.files[l][p]=cf(W);S.flash[l+'|'+p]=1;out.revived={node:l,winner:w};return}
var cp=cname(p,L.mtime,L.hash),ex=S.files[l][cp];
if(!ex||ex.deleted)setFile(l,cp,L.content,L.mtime);
S.conflict={path:p,copy:cp,node:l,winner:w,lose:L.content,win:W.content,at:W.mtime};
S.files[l][p]=cf(W);S.flash[l+'|'+p]=1;out.conflict=true;
});
}
function syncAll(){var out={};pass(out);pass(out);return out}
function say(title,body){$('#pgconflict-status').innerHTML='<p><strong>'+title+'</strong>'+body+'</p>'}
function run(){
var t=$('#pgconflict-track');t.classList.remove('pgconflict-go');
if(still())return;
void t.offsetWidth;t.classList.add('pgconflict-go');
}
function edit(id){
if(S.conflict)return;
var v=$('#pgconflict-val-'+id).value,f=S.files[id][MAIN],o=other(id);
if(v==='del'){
if(f.deleted){say('Nothing to delete.',MAIN+' is already deleted on '+NAME[id]+'.');return}
put(id,MAIN,null);
}else{
if(!f.deleted&&f.content===v){say('No new version.','The content is unchanged, so '+NAME[id]+' keeps the same version vector.');return}
put(id,MAIN,v);
}
if(cmp(S.files.osl[MAIN].vec,S.files.lis[MAIN].vec)===2)say('Two concurrent versions.','Each server now holds a change the other has not seen. Press Sync servers to see how they settle it.');
else say(NAME[id]+(v==='del'?' deleted the file.':' saved '+v+'.'),NAME[o]+' has not seen it yet. Change '+NAME[o]+' too to cause a conflict, or sync now.');
render();
}
function sync(){
var out=syncAll(),c=S.conflict;
run();
if(out.conflict)say('Conflict: both versions kept.','Neither change had seen the other. Every server picks the same winner, the later saved file: '+c.win+' from '+NAME[c.winner]+' at '+clock(c.at)+'. '+NAME[c.node]+' first kept its '+c.lose+' as a conflict copy, then took the winner. The copy is a normal file, so it replicated too. Now choose a resolution.');
else if(out.revived)say('The edit beat the deletion.','A concurrent edit always wins over a deletion, so '+NAME[out.revived.node]+' fetched the file back from '+NAME[out.revived.winner]+'. No conflict was opened.');
else if(out.merged)say('Same change twice: histories merged.','Both servers made the same change on their own. The version vectors are merged and no conflict is opened.');
else if(out.took&&out.took.del)say('Deletion propagated.',NAME[out.took.dst]+' had not changed the file, so the deletion applied there. Its file was kept as a retained version you can restore.');
else if(out.took)say('No conflict: one version followed the other.',NAME[out.took.dst]+' had not changed the file, so the newer version replaced it. The replaced file was kept as a retained version.');
else say('Already in sync.','Both servers hold the same versions. Save a change first.');
render();
}
function resolve(){
var c=S.conflict;if(!c)return;
var kind=$('#pgconflict-res').value,n=c.node,F=S.files[n][c.copy];
if(kind==='keep_both')say('Kept both.','The conflict is settled. '+c.win+' stays in '+MAIN+' and the '+c.lose+' copy stays as a normal file on both servers.');
else if(kind==='keep_current'){
S.clock+=37000;retain(n,c.copy,F,'restored');setFile(n,c.copy,null,S.clock);
say('Kept the current version.',MAIN+' stays at '+c.win+'. The '+c.lose+' copy was deleted on both servers, and each kept it as a retained version, so you can still restore it.');
}else{
put(n,c.path,F.content,'restored');setFile(n,c.copy,null,S.clock);
say('Kept the copy.',NAME[n]+' checked the copy and put '+c.lose+' back in '+MAIN+'. The '+c.win+' version was retained first. The change replicated as a normal edit.');
}
S.conflict=null;S.resolved=true;
syncAll();run();render();
}
function restore(){
var id=$('#pgconflict-ver').value,v=S.retained.filter(function(x){return x.id===id})[0];
if(!v)return;
var cur=S.files[v.node][v.path],was=cur&&!cur.deleted;
put(v.node,v.path,v.content,'restored');
syncAll();run();
say('Restored '+v.content+' on '+NAME[v.node]+'.','The retained copy was checked against its recorded hash and put back at '+short(v.path)+'. '+(was?'The file it replaced was retained first. ':'')+'A restore is a new edit, so it replicated to '+NAME[other(v.node)]+'.');
render();
}
function row(id,p,f){
var cls=[];
if(p!==MAIN)cls.push('pgconflict-copy');
if(f.deleted)cls.push('pgconflict-gone');
if(S.flash[id+'|'+p]&&!still())cls.push('pgconflict-new');
var vec='osl:'+f.vec.osl+' lis:'+f.vec.lis;
return '<li class="'+cls.join(' ')+'"><span class="pgconflict-name">'+p+'</span><span class="pgconflict-meta">'+(f.deleted?'<span>deleted</span>':'<strong>'+f.content+'</strong>')+(p!==MAIN?'<span class="pgconflict-tag">conflict copy</span>':'')+'<span>'+vec+'</span><span>'+clock(f.mtime)+'</span></span></li>';
}
// Drawing: the two server islands, a boat for each version the other server
// has not seen yet, and a second paper where a conflict copy is kept.
function scene(){
var P=EridianPlay,W=P.W,svg=$('#pgconflict-scene');if(!W||!svg)return;
var wide=P.wide(),w=wide?640:380,h=214,m=w/2,X={osl:66,lis:w-66},y=92,c=S.conflict,k=cmp(S.files.osl[MAIN].vec,S.files.lis[MAIN].vec);
var word=c?'Open conflict':k!==0?'Not synced':'In sync',s=W.waves(8,14,w-30,h-50,wide?9:6,3),said=[];
s+=P.lane(c?'w-route-off':k===0?'w-route':'w-lane',X.osl+40,y+10,X.lis-40,y+10);
IDS.forEach(function(id,i){
var fs=S.files[id],f=fs[MAIN],n=Object.keys(fs).filter(function(p){return p!==MAIN&&!fs[p].deleted}).length,val=f.deleted?'deleted':f.content;
s+=W.server(X[id],y,{lit:true,copy:!f.deleted,look:i})+(n?W.file(X[id]+6,y+17,1):'')+W.label(X[id],y+38,NAME[id],id==='osl'?'Oslo':'Lisbon','','middle',val+(n?' + '+n+(n>1?' copies':' copy'):''));
said.push(NAME[id]+' holds '+MAIN+' '+(f.deleted?'as deleted':'at '+val)+(n?' and '+n+' conflict '+(n>1?'copies':'copy'):''));
if(k===2||k===(i?-1:1)){var bx=m+(i?1:-1)*(wide?104:44);s+='<g class="w-bob">'+P.at(bx,y+52,W.boat(),i===1,wide?1.1:.85)+'</g>'+W.label(bx,y+(wide?84:78),val,'','w-quiet')}});
// An open conflict: the two versions have met at the buoy and both are kept.
if(c)IDS.forEach(function(id,i){var bx=m+(i?1:-1)*(wide?44:32),val=id===c.winner?c.win:c.lose;s+=P.at(bx,y+52,W.boat(),i===1,wide?1.1:.85)+W.label(bx,y+(wide?84:78),val,'',id===c.winner?'':'w-quiet')});
s+=W.buoy(m,y+56)+W.label(m,y+104,word,'',!c&&k===0?'w-on':'');
P.set(svg,w,h,s,said.join('; ')+'. '+word+(c?': the two versions met at the buoy; '+c.win+' won and '+c.lose+' is kept as a conflict copy.':k===2?': each island has a boat with a version the other has not seen.':k!==0?': one boat carries the newer version across.':'.'))}
EridianPlay.onresize(scene);
function render(){
IDS.forEach(function(id){
var fs=S.files[id],h=row(id,MAIN,fs[MAIN]);
Object.keys(fs).sort().forEach(function(p){if(p!==MAIN&&!fs[p].deleted)h+=row(id,p,fs[p])});
$('#pgconflict-files-'+id).innerHTML=h;
$('#pgconflict-val-'+id).disabled=$('#pgconflict-save-'+id).disabled=!!S.conflict;
});
S.flash={};
var c=S.conflict,wait=cmp(S.files.osl[MAIN].vec,S.files.lis[MAIN].vec)!==0;
var st=c?'clash':wait?'wait':'ok',pill=$('#pgconflict-pill');
pill.textContent=c?'Open conflict':wait?'Not synced':'In sync';
pill.setAttribute('data-s',st);$('#pgconflict-track').setAttribute('data-s',st);
$('#pgconflict-res').disabled=$('#pgconflict-resolve').disabled=!c;
$('#pgconflict-res-n').textContent=c?MAIN+' on '+NAME[c.node]:'none';
var sel=$('#pgconflict-ver'),h2='',first=S.retained.filter(function(v){return v.path===MAIN})[0];
S.retained.forEach(function(v){h2+='<option value="'+v.id+'">'+v.content+DOT+short(v.path)+DOT+NAME[v.node]+DOT+REASON[v.reason]+' '+clock(v.at)+'</option>'});
sel.innerHTML=h2||'<option value="">No retained versions yet</option>';
if(first)sel.value=first.id;
sel.disabled=$('#pgconflict-restore').disabled=!S.retained.length;
$('#pgconflict-ver-n').textContent=S.retained.length;
var step=c?3:S.resolved?4:wait?2:1;
[].forEach.call($('#pgconflict-steps').children,function(li,i){
li.className=i+1===step?'pgconflict-on':i+1<step?'pgconflict-done':'';
if(i+1===step)li.setAttribute('aria-current','step');else li.removeAttribute('aria-current');
});
scene();
}
function reset(){
init();
$('#pgconflict-val-osl').value=E+'2.60';$('#pgconflict-val-lis').value=E+'2.90';$('#pgconflict-res').value='keep_both';
$('#pgconflict-track').classList.remove('pgconflict-go');
say('Ready.','Both servers hold the same '+MAIN+' at '+E+'2.40. Save a different fare on each, then sync.');
render();
}
$('#pgconflict-save-osl').addEventListener('click',function(){edit('osl')});
$('#pgconflict-save-lis').addEventListener('click',function(){edit('lis')});
$('#pgconflict-sync').addEventListener('click',sync);
$('#pgconflict-resolve').addEventListener('click',resolve);
$('#pgconflict-restore').addEventListener('click',restore);
$('#pgconflict-reset').addEventListener('click',reset);
reset();
})();

// ---- cache ----
(()=>{
const root=document.getElementById('pg-cache'),$=id=>root.querySelector('#pgc-'+id)
const paths=['/assets/app.css','/assets/logo.svg','/index.html'],X=['14%','50%','86%'],HOP=340
const tok=$('tok'),board=$('board'),slots=$('slots'),mode=$('mode'),path=$('path'),scope=$('scope'),badge=$('badge'),text=$('text')
const intro='Nothing is cached yet. The first request for a file has to travel to the origin.'
const D=' '+String.fromCharCode(183)+' '
let ver,cache,seq,n,timers=[],pending=null
paths.forEach(p=>path.add(new Option(p,p)))
const still=()=>document.body.classList.contains('pg-still')||matchMedia('(prefers-reduced-motion: reduce)').matches
function init(){
ver={};cache={};seq=0;n={req:0,hit:0,org:0,loc:0}
paths.forEach(p=>ver[p]=1)
mode.value='proxy';path.value=paths[0];scope.value='path'
say('ready','READY',intro)
render()
}
function say(kind,label,msg){badge.dataset.k=kind;badge.textContent=label;text.textContent=msg}
// Drawing: the viewer's raft, the edge island with one crate per cached file
// (a faded crate is a purged copy) and the origin island.
function scene(){
const P=EridianPlay,W=P.W,svg=$('scene');if(!W||!svg)return
const share=mode.value==='share',wide=P.wide(),w=wide?640:400,h=wide?140:132,y=wide?84:80,xe=w/2,xo=w*.86
let s=W.waves(8,14,w-30,h-40,wide?9:6,9),n=0,bad=0
s+=P.lane('w-lane',w*.14+22,y+14,xe-58,y+8)+P.lane(share?'w-route-off':'w-lane',xe+58,y+8,xo-38,y+6)
s+=P.at(w*.14,y+14,W.visitor())+W.server(xo,y,{lit:true,dim:share,copy:true,look:1})
s+=W.island(xe,y,54)+W.tree(xe-36,y+4,.75)+W.house(xe-14,y-6,{lit:true,flag:true})
paths.forEach((p,i)=>{
const e=cache[p],at=W.P(xe,y+2,20+i*13,-10)
if(share)s+=W.file(at[0],at[1]+4,1)
else if(e&&e.bad){bad++;s+='<g opacity=".45">'+W.crate(at[0],at[1])+'</g>'}
else if(e){n++;s+=W.crate(at[0],at[1],0,true)}
})
P.set(svg,w,h,s,share?'A viewer on a raft and the edge island, which holds the three files in its share folder. The origin island is not in the path.':'A viewer on a raft, the edge island and the origin island. The edge holds '+n+' cached '+(n===1?'copy':'copies')+(bad?' and '+bad+' purged':'')+' of 3 files.')
}
EridianPlay.onresize(scene)
function render(bump){
const share=mode.value==='share'
board.classList.toggle('pgc-off',share)
$('shelf-title').textContent=share?'Share folder on the edge'+D+'synced files':'Edge cache'+D+'purge sequence '+seq
$('edge-sub').textContent=share?'share folder':'disk cache'
$('org-sub').textContent=share?'not in the path':'your upstream'
slots.textContent=''
paths.forEach(p=>{
const li=document.createElement('li'),a=document.createElement('span'),b=document.createElement('em'),e=cache[p]
a.textContent=p
if(share){li.className='pgc-full';b.textContent='v'+ver[p]+D+'synced'}
else if(!e)b.textContent='empty'
else if(e.bad){li.className='pgc-bad';b.textContent='v'+e.v+D+'purged'}
else{li.className='pgc-full';b.textContent='v'+e.v+D+'mark '+e.mark}
if(p===path.value)li.classList.add('pgc-sel')
li.append(a,b);slots.append(li)
})
Object.keys(n).forEach(k=>{
const el=$('n-'+k)
el.textContent=n[k]
el.classList.remove('pgc-bump')
if(bump&&bump.includes(k)&&!still()){void el.offsetWidth;el.classList.add('pgc-bump')}
})
scene()
}
function flush(){
timers.forEach(clearTimeout);timers=[]
tok.classList.remove('pgc-on')
if(pending){const done=pending;pending=null;done()}
}
function travel(hops,done){
flush()
pending=done
if(still()){flush();return}
tok.style.transition='none';tok.style.left=X[hops[0]];void tok.offsetWidth;tok.style.transition=''
tok.classList.add('pgc-on')
hops.slice(1).forEach((h,i)=>timers.push(setTimeout(()=>{tok.style.left=X[h]},i*HOP+30)))
timers.push(setTimeout(flush,(hops.length-1)*HOP+80))
}
$('send').onclick=()=>{
flush()
const p=path.value
n.req++
if(mode.value==='share'){
n.loc++
travel([0,1,0],()=>{say('hit','200'+D+'SHARE FILE','Served v'+ver[p]+' of '+p+' straight from the share folder on the edge. No origin request and no cache involved.');render(['req','loc'])})
return
}
const e=cache[p]
if(e&&!e.bad){
n.hit++
const late=ver[p]>e.v?' The origin already has v'+ver[p]+', but the edge keeps serving v'+e.v+' until the copy expires or you purge it.':' The origin was not contacted.'
travel([0,1,0],()=>{say('hit','X-CACHE: HIT','Served v'+e.v+' of '+p+' from the edge disk.'+late);render(['req','hit'])})
return
}
const why=e?'The cached copy was purged':'The edge had no copy of '+p
n.org++
cache[p]={v:ver[p],mark:seq}
travel([0,1,2,1,0],()=>{say('miss','X-CACHE: MISS',why+', so it fetched v'+ver[p]+' from the origin once, stored it with purge mark '+seq+' and replied. The next request is a hit.');render(['req','org'])})
}
$('purge').onclick=()=>{
flush()
if(mode.value==='share'){
say('no','REFUSED','A share-based service has no edge cache, so a purge is refused. To update what viewers get, change the file and let sync deliver it.')
render();return
}
seq++
const s=scope.value,p=path.value,hit=paths.filter(q=>cache[q]&&!cache[q].bad&&(s==='all'||(s==='path'?q===p:q.startsWith('/assets/'))))
hit.forEach(q=>cache[q].bad=true)
const what=s==='all'?'everything':s==='path'?p:'prefix /assets/'
say('purge','202'+D+'PURGE '+seq,'Purge '+seq+' accepted for '+what+'. '+(hit.length?hit.length+' cached '+(hit.length>1?'copies were':'copy was')+' stored before it and '+(hit.length>1?'are':'is')+' now invalid. The origin was not contacted; the next request refetches.':'No cached copy matched, so nothing changes for viewers.'))
render()
}
$('edit').onclick=()=>{
flush()
const p=path.value
ver[p]++
if(mode.value==='share')say('ready','FILE CHANGED',p+' is now v'+ver[p]+'. Sync copies it into the share folder on the edge, so the next request serves v'+ver[p]+' with no purge.')
else{
const e=cache[p]
say('ready','ORIGIN CHANGED','The origin now holds v'+ver[p]+' of '+p+'. '+(e&&!e.bad?'The edge still has v'+e.v+' cached. Send a request to see what viewers get, then purge.':'The edge has no valid copy, so the next request fetches v'+ver[p]+'.'))
}
render()
}
mode.onchange=()=>{
flush()
say('ready',mode.value==='share'?'SHARE FOLDER':'PROXY ORIGIN',mode.value==='share'?'This service now serves files from a share folder that sync keeps on the edge. Send a request: the origin counter stays put.':'This service now fetches from an origin and caches on the edge. Send a request to fill the cache.')
render()
}
path.onchange=()=>{flush();render()}
$('reset').onclick=()=>{timers.forEach(clearTimeout);timers=[];pending=null;tok.classList.remove('pgc-on');init()}
init()
})();

// ---- rollout ----
(()=>{
const root=document.getElementById('pg-rollout')
if(!root)return
const $=s=>root.querySelector(s)
const N=12,PLANS={canary:[10,50,100],two:[25,100],all:[100]},FAULTS={none:[],early:[1],late:[4],both:[1,4]}
const line=$('#pgrollout-line'),go=$('#pgrollout-go'),back=$('#pgrollout-back'),plan=$('#pgrollout-plan'),mode=$('#pgrollout-mode'),fault=$('#pgrollout-fault'),max=$('#pgrollout-max'),status=$('#pgrollout-status'),pill=$('#pgrollout-state')
const PHASES={idle:'Ready',running:'Running',paused:'Paused',completed:'Completed',rolled_back:'Rolled back'}
let nodes=[],pcts=[],phase='idle',stage=-1,waiting=false,baking=false,timers=[]
const still=()=>document.body.classList.contains('pg-still')||matchMedia('(prefers-reduced-motion: reduce)').matches
const later=(fn,ms)=>{const t=setTimeout(()=>{timers=timers.filter(x=>x!==t);fn()},ms);timers.push(t)}
const clear=()=>{timers.forEach(clearTimeout);timers=[]}
const name=p=>'E'+String(p+1).padStart(2,'0')
const edges=n=>n+(n===1?' edge':' edges')
const sizes=()=>pcts.map(pc=>Math.ceil(pc*N/100))
function reset(){
clear()
pcts=PLANS[plan.value]
const bad=FAULTS[fault.value],cut=sizes()
phase='idle';stage=-1;waiting=baking=false
line.textContent=''
nodes=Array.from({length:N},(_,p)=>{
const s=cut.findIndex(c=>p<c),li=document.createElement('li')
li.className='pgrollout-node'+(p===0||cut.includes(p)?' pgrollout-first':'')+(bad.includes(p)?' pgrollout-fault':'')
li.innerHTML='<span class="pgrollout-stg" aria-hidden="true">'+(p===0||cut.includes(p)?'Stage '+(s+1):'')+'</span><span class="pgrollout-dot" aria-hidden="true"></span><span class="pgrollout-name">'+name(p)+'</span><span class="pgrollout-sr">, stage '+(s+1)+(bad.includes(p)?', will reject the change':'')+', </span><span class="pgrollout-rev"></span>'
line.append(li)
return {p,stage:s,status:'pending',rev:7,target:8,fault:bad.includes(p),li}
})
render()
}
function release(s){
const batch=nodes.filter(n=>n.stage===s),step=Math.min(220,1400/batch.length)
batch.forEach((n,i)=>{
n.status='applying'
later(()=>{
if(n.fault)n.status='failed'
else{n.status='applied';n.rev=8}
evaluate()
},still()?0:650+i*step)
})
render()
}
function evaluate(){
if(phase==='running'){
const failed=nodes.filter(n=>n.status==='failed').length
if(failed>+max.value)phase='paused'
else if(!nodes.some(n=>n.status==='applying')){
if(stage===pcts.length-1)phase='completed'
else if(mode.value==='manual')waiting=true
else if(!baking){baking=true;later(()=>{baking=false;advance()},1500)}
}
}
render()
}
function advance(){
if(phase==='idle')phase='running'
waiting=false
stage++
release(stage)
}
function rollback(){
clear()
phase='rolled_back';waiting=baking=false
nodes.forEach(n=>{n.status='applying';n.target=9})
render()
later(()=>{nodes.forEach(n=>{n.status='restored';n.rev=9});render()},still()?0:800)
}
function message(){
const cut=sizes(),total=pcts.length,out=cut[stage]||0,rest=N-out
const failed=nodes.filter(n=>n.status==='failed'),names=failed.map(n=>name(n.p)).join(' and ')
const head='Stage '+(stage+1)+' of '+total
if(phase==='idle')return ['Ready','All 12 edges serve revision r7. This plan releases r8 to '+cut.join(', then ')+' of 12 edges'+(total>1?', one stage at a time.':', in a single stage.')]
if(phase==='paused')return ['Paused at stage '+(stage+1),edges(failed.length)+' failed (max '+max.value+'): '+names+' rejected the change. '+out+' of 12 edges were released'+(rest?'; the other '+rest+' still serve r7 and never received r8.':', so no edge was held back.')+' Roll back to restore the previous spec.']
if(phase==='completed')return ['Every stage applied',failed.length?(N-failed.length)+' edges serve r8. '+names+' failed, within the '+max.value+' tolerated, so the rollout did not pause. Roll back still restores the previous spec.':'All 12 edges acknowledged r8. Roll back is still available.']
if(phase==='rolled_back')return nodes.some(n=>n.status==='applying')?['Rolling back','The r7 spec is being sent to all 12 edges at once, as new revision r9.']:['Rolled back to revision r7','Its spec was written as new revision r9 and sent to every edge at once, not in stages. All 12 edges serve it again.']
if(waiting)return [head+' complete','Every released edge is accounted for; waiting for you to release the next stage. '+edges(rest)+' still serve r7.']
if(baking)return [head+' complete','Baking. The next stage releases by itself after the bake time (shortened here). '+edges(rest)+' still serve r7.']
return [head+' released',out+' of 12 edges get r8; each must acknowledge it. '+(rest?'The other '+rest+' keep serving r7.':'No edge is held back.')]
}
// Drawing: one island per stage with a house per edge. A flag and a paper
// mark a house with the new spec; an amber mark is an edge that rejected it.
function scene(){
const P=EridianPlay,W=P.W,svg=$('#pgrollout-scene');if(!W||!svg||!nodes.length)return
const wide=P.wide(),w=wide?640:380,h=216,d=28,now=phase==='rolled_back'?9:8
const groups=sizes().map((c,i)=>{const list=nodes.filter(n=>n.stage===i),k=list.length,cols=k<3?k:k<5?2:k<10?3:4,rows=Math.ceil(k/cols);return {list,cols,rows,rx:((cols-1)+(rows-1))*d/2*.866+22}})
const gap=wide?72:40,total=groups.reduce((a,g)=>a+2*g.rx,0)+gap*(groups.length-1),said=[]
let x=(w-total)/2,s=W.waves(8,14,w-30,h-50,wide?9:6,13)
groups.forEach((g,i)=>{
const cx=x+g.rx,cy=84+(i%2)*6
x+=2*g.rx+gap
s+=W.island(cx,cy,g.rx)
const spots=g.list.map((n,j)=>{const at=W.P(cx,cy-1,(j%g.cols-(g.cols-1)/2)*d,(Math.floor(j/g.cols)-(g.rows-1)/2)*d);return {n,x:at[0],y:at[1]}})
spots.slice().sort((a,b)=>a.y-b.y).forEach(q=>{
s+=P.at(W.n(q.x),W.n(q.y),W.house(0,0,{lit:true,flag:q.n.rev===8}),false,.6)
if(q.n.status==='failed')s+='<circle cx="'+W.n(q.x+3)+'" cy="'+W.n(q.y-33)+'" r="6" fill="'+W.C.lit+'" stroke="'+W.C.ink+'" stroke-width=".8"/><path d="M'+W.n(q.x+3)+' '+W.n(q.y-36.2)+'v3.800m0 2.200v.200" stroke="'+W.C.ink+'" stroke-width="1.500" stroke-linecap="round"/>'
else if(q.n.rev===8)s+=W.file(q.x+12,q.y+6,.7)
})
if(i===0&&groups.length>1)s+=W.bird(spots[0].x-1,spots[0].y-26)
const on=g.list.filter(n=>n.rev===now).length,bad=g.list.filter(n=>n.status==='failed').length,first=name(g.list[0].p),last=name(g.list[g.list.length-1].p)
const state=on+' of '+g.list.length+' on r'+now
s+=W.label(cx,cy+g.rx/2+26,'Stage '+(i+1),first===last?first:first+' to '+last,bad?'':on===g.list.length?'w-on':'','middle',bad?bad+' failed':state)
said.push('stage '+(i+1)+', '+edges(g.list.length)+': '+state+(bad?', '+bad+' failed':''))
})
P.set(svg,w,h,s,'One island per stage, one house per edge; a flag and a paper mark a house with the new spec'+(groups.length>1?', and the canary sits on the first stage':'')+'. '+said.join('; ')+'.')
}
EridianPlay.onresize(scene)
function render(){
const DOTS=String.fromCharCode(8230)
nodes.forEach(n=>{
n.li.dataset.state=n.status
n.li.children[1].textContent=n.status==='failed'?'!':n.status==='applied'||n.status==='restored'?String.fromCharCode(10003):''
n.li.children[4].textContent=n.status==='failed'?'failed':n.status==='applying'?'r'+n.target+DOTS:'r'+n.rev
})
const now=phase==='rolled_back'?9:8
pill.textContent=PHASES[phase]
pill.dataset.phase=phase
$('#pgrollout-stage').textContent='Stage '+(stage<0?'0':stage+1)+' of '+pcts.length
$('#pgrollout-count').textContent='r'+now+' on '+nodes.filter(n=>n.rev===now).length+' of 12'
$('#pgrollout-failed').textContent=nodes.filter(n=>n.status==='failed').length+' failed'
const label=phase==='idle'?'Start rollout':phase==='running'?(waiting?'Release stage '+(stage+2):baking?'Baking'+DOTS:'Applying'+DOTS):PHASES[phase]
if(go.textContent!==label)go.textContent=label
go.setAttribute('aria-disabled',String(!(phase==='idle'||waiting)))
back.setAttribute('aria-disabled',String(!['running','paused','completed'].includes(phase)))
const [title,text]=message()
if(status.dataset.text!==title+text){
status.dataset.text=title+text
status.innerHTML='<b></b><span></span>'
status.children[0].textContent=title
status.children[1].textContent=text
}
scene()
}
go.onclick=()=>{if(go.getAttribute('aria-disabled')!=='true')advance()}
back.onclick=()=>{if(back.getAttribute('aria-disabled')!=='true')rollback()}
$('#pgrollout-reset').onclick=reset
plan.onchange=mode.onchange=fault.onchange=max.onchange=reset
reset()
})();

// ---- storage ----
(()=>{
const root=document.getElementById('pg-storage')
if(!root)return
const get=id=>root.querySelector('#pg-storage-'+id)
const fleet=get('fleet'),sites=get('sites'),copies=get('copies'),size=get('size'),canvas=get('canvas'),ctx=canvas.getContext('2d')
const NAMES='NYC FRA LON SIN TYO SYD SAO AMS PAR MAD DUB STO WAW MIL VIE ZRH TOR CHI DAL SEA LAX MIA BOM SEL'.split(' ')
const WEIGHTS=[9,7,6,5,5,4,4,3,3,3,2,2,2,2,2,1,1,1,1,1,1,1,1,1]
const MONO='ui-monospace,Menlo,Consolas,monospace'
let model,cur=[],raf=0,timer=0,cw=0,ch=0
const still=()=>document.body.classList.contains('pg-still')||matchMedia('(prefers-reduced-motion: reduce)').matches
function alloc(n,k){
const w=WEIGHTS.slice(0,k),tot=w.reduce((a,b)=>a+b,0),rest=n-k
const out=w.map(x=>1+Math.floor(rest*x/tot))
let left=n-out.reduce((a,b)=>a+b,0)
w.map((x,i)=>[rest*x/tot%1,i]).sort((a,b)=>b[0]-a[0]||a[1]-b[1]).slice(0,left).forEach(p=>out[p[1]]++)
return out
}
const trim=v=>(v>=100?v.toFixed(0):v.toFixed(1)).replace(/\.0$/,'')
function bytes(g){return g>=1048576?trim(g/1048576)+' PiB':g>=1024?trim(g/1024)+' TiB':trim(g)+' GiB'}
function pct(f){const v=f*100;return (v>=10||v===Math.round(v)?Math.round(v):v.toFixed(1))+'%'}
function compute(){
const N=+fleet.value,k=+sites.value,c=+copies.value,S=+size.value,n=alloc(N,k)
const eff=n.map(x=>c?Math.min(c,x):x),sum=eff.reduce((a,b)=>a+b,0)
return {N,k,c,S,n,eff,sum,frac:eff.map((e,i)=>e/n[i]),short:n.map(x=>c>x),shortCount:n.filter(x=>c>x).length,full:S*N,plan:S*sum}
}
function box(x,y,w,h,r){
ctx.beginPath();ctx.moveTo(x+r,y);ctx.arcTo(x+w,y,x+w,y+h,r);ctx.arcTo(x+w,y+h,x,y+h,r);ctx.arcTo(x,y+h,x,y,r);ctx.arcTo(x,y,x+w,y,r);ctx.closePath()
}
function paint(fr){
if(!cw)return
const m=model,dpr=window.devicePixelRatio||1
ctx.setTransform(dpr,0,0,dpr,0,0)
ctx.clearRect(0,0,cw,ch)
const cols=cw>=500?4:3,rows=Math.ceil(m.k/cols),cellW=cw/cols,cellH=ch/rows,pad=7,top=21
const maxN=Math.max(...m.n)
let s=18
for(;s>3;s--)if(Math.floor((cellW-2*pad)/s)*Math.floor((cellH-top-pad)/s)>=maxN)break
const per=Math.floor((cellW-2*pad)/s),d=s-(s>6?2:1)
ctx.textBaseline='alphabetic'
m.n.forEach((n,i)=>{
const x0=(i%cols)*cellW,y0=Math.floor(i/cols)*cellH
box(x0+2,y0+2,cellW-4,cellH-4,8)
ctx.fillStyle='#fff';ctx.fill()
ctx.lineWidth=m.short[i]?2:1;ctx.strokeStyle=m.short[i]?'#b3261e':'#bfcbd2';ctx.stroke()
ctx.font='bold 11px '+MONO;ctx.textAlign='left';ctx.fillStyle='#0b1b26'
ctx.fillText(NAMES[i]+(m.short[i]?' !':''),x0+pad+1,y0+15)
ctx.font='10px '+MONO;ctx.textAlign='right';ctx.fillStyle=m.short[i]?'#b3261e':'#51626d'
ctx.fillText(n+String.fromCharCode(215)+pct(m.frac[i]),x0+cellW-pad-1,y0+15)
const f=fr[i],hgt=f>=.999?d:Math.max(1.5,d*f)
ctx.fillStyle='#d3dbe0'
for(let j=0;j<n;j++)ctx.fillRect(x0+pad+(j%per)*s,y0+top+Math.floor(j/per)*s,d,d)
ctx.fillStyle='#0a7a55'
for(let j=0;j<n;j++)ctx.fillRect(x0+pad+(j%per)*s,y0+top+Math.floor(j/per)*s+d-hgt,d,hgt)
})
}
function animate(){
cancelAnimationFrame(raf)
const to=model.frac
if(still()||!cw){cur=to.slice();paint(cur);return}
const from=to.map((v,i)=>cur[i]===undefined?1:cur[i]),t0=performance.now()
const step=t=>{
const p=Math.min(1,Math.max(0,(t-t0)/380)),e=1-Math.pow(1-p,3)
cur=to.map((v,i)=>from[i]+(v-from[i])*e)
paint(cur)
if(p<1)raf=requestAnimationFrame(step)
}
raf=requestAnimationFrame(step)
}
function fit(){
const w=Math.floor(canvas.parentNode.clientWidth-20)
if(w<=0)return
const rows=Math.ceil(+sites.value/(w>=500?4:3)),h=w>=500?Math.max(300,rows*62):Math.max(rows*66,200)
if(w===cw&&h===ch)return
cw=w;ch=h
const dpr=window.devicePixelRatio||1
canvas.style.height=h+'px'
canvas.width=Math.round(w*dpr);canvas.height=Math.round(h*dpr)
cancelAnimationFrame(raf)
if(model){cur=model.frac.slice();paint(cur)}
}
function update(){
const m=model=compute()
get('fleet-out').textContent=m.N
fleet.setAttribute('aria-valuetext',m.N+' servers')
get('full').textContent=bytes(m.full)
get('plan').textContent=bytes(m.plan)
get('planbar').style.width=(m.plan/m.full*100)+'%'
const saved=1-m.plan/m.full
get('save').textContent=pct(saved)
get('save-note').textContent=saved?'less disk, saves '+bytes(m.full-m.plan):'no saving against full replication'
get('total').textContent=m.sum+' of '+m.N+' servers'
get('cover').textContent=m.k+' of '+m.k
const sh=get('short')
sh.textContent=m.shortCount
sh.className=m.shortCount?'pgs-warn':''
const lo=Math.min(...m.frac),hi=Math.max(...m.frac)
get('each').textContent=(lo===hi?pct(lo):pct(lo)+' to '+pct(hi))+' of the share'
let text
if(!m.c)text='Full replication: all '+m.N+' servers keep every file, so the share needs '+bytes(m.full)+'. Choose a copy count to see what selective placement saves.'
else{
text=m.c+(m.c===1?' copy':' copies')+' per site keeps '+m.sum+' copies of every file across '+m.k+' sites and needs '+bytes(m.plan)+(saved?', '+pct(saved)+' less than full replication ('+bytes(m.full)+').':', the same as full replication.')+' Every site still holds the whole share. Stable hashing spreads files across its servers, so losing a server moves only the files it held.'
if(m.shortCount)text+=' '+m.shortCount+(m.shortCount===1?' site has':' sites have')+' fewer than '+m.c+' servers: every server there keeps everything and the site is flagged insufficient.'
}
get('result').textContent=text
canvas.setAttribute('aria-label','Fleet map: '+m.N+' servers in '+m.k+' sites. '+text)
clearTimeout(timer)
timer=setTimeout(()=>{get('status').textContent=text},500)
fit()
animate()
}
;[fleet,sites,copies,size].forEach(el=>{el.addEventListener('input',update);el.addEventListener('change',update)})
get('reset').addEventListener('click',()=>{fleet.value=300;sites.value='12';copies.value='2';size.value='100';update()})
// In the next frame: resizing the canvas inside the callback makes Safari report a loop.
if(window.ResizeObserver)new ResizeObserver(()=>requestAnimationFrame(()=>fit())).observe(canvas.parentNode)
update()
})();

// ---- reconnect ----
(()=>{
const root=document.getElementById('pg-reconnect')
if(!root)return
const $=id=>root.querySelector('#'+id)
const N=6,MAX=5,TICK=340,DOT=' '+String.fromCharCode(183)+' '
const names={par:'Paris',fra:'Frankfurt',lis:'Lisbon'}
const map=$('pgrc-map'),pick=$('pgrc-pick'),toggle=$('pgrc-toggle'),edit=$('pgrc-edit'),status=$('pgrc-status'),tally=$('pgrc-tally'),steps=[...$('pgrc-steps').children]
const card=id=>'<article class="pgrc-card" data-id="'+id+'" aria-label="'+names[id]+'"><div class="pgrc-top"><span class="pgrc-code">'+id.toUpperCase()+'</span><span class="pgrc-name">'+names[id]+'</span><span class="pgrc-role">'+(id==='fra'?'Edits here':'Receives')+'</span></div><div class="pgrc-file"><span>timetable.csv</span><strong class="pgrc-ver"></strong></div><div class="pgrc-chunks" aria-hidden="true">'+'<i></i>'.repeat(N)+'</div><p class="pgrc-state"></p><ol class="pgrc-stops" aria-hidden="true">'+Array.from({length:MAX},(_,i)=>'<li><b>'+(i+1)+'</b></li>').join('')+'</ol></article>'
const link=(id,dir)=>'<div class="pgrc-link" data-for="'+id+'" data-dir="'+dir+'" aria-hidden="true"><i></i><b></b></div>'
map.innerHTML=card('par')+link('par','back')+card('fra')+link('lis','fwd')+card('lis')
const still=()=>document.body.classList.contains('pg-still')||matchMedia('(prefers-reduced-motion: reduce)').matches
const peer=()=>({held:1,got:[1],target:0,staged:0,phase:'idle',sent:0,from:1,kept:0})
let s,timer=null
function fresh(){s={ver:1,off:null,was:null,msg:'start',peers:{par:peer(),lis:peer()}}}
function step(){
let more=false
for(const id of ['par','lis']){
const p=s.peers[id]
if(s.off===id)continue
if(p.held>=s.ver){p.phase='idle';continue}
if(p.phase==='idle'){p.phase='read';more=true;continue}
if(p.target!==s.ver){p.target=s.ver;p.staged=0;p.kept=0}
p.phase='fetch'
p.staged++
p.sent++
if(p.staged>=N){
p.held=p.target;p.got.push(p.held);p.staged=0;p.target=0;p.phase='idle'
if(s.was===id&&s.msg==='catching')s.msg='caught'
}else more=true
}
return more
}
function run(){
if(still()){clearTimeout(timer);timer=null;while(step());render();return}
render()
if(!timer)timer=setTimeout(tick,TICK)
}
function tick(){
timer=null
if(still()){run();return}
const more=step()
render()
if(more)timer=setTimeout(tick,TICK)
}
const plural=(n,w)=>n+' '+w+(n===1?'':'s')
function text(){
const id=s.off||s.was,p=id&&s.peers[id],n=names[id],other=names[id==='par'?'lis':'par']
switch(s.msg){
case 'start':return 'Every server holds v1 of timetable.csv. Pick a server and disconnect it.'
case 'edit':return 'Frankfurt saved v'+s.ver+'. Both peers find it in the Frankfurt inventory and fetch it chunk by chunk.'
case 'max':return 'This simulation stops at v'+MAX+'. Reconnect or reset to continue.'
case 'off':return p.staged?n+' is cut off mid-transfer. The '+plural(p.staged,'checked chunk')+' of v'+p.target+' stay staged on its disk.':n+' is cut off. It keeps the v'+p.held+' it already holds. Now edit the file in Frankfurt.'
case 'behind':return n+' is '+plural(s.ver-p.held,'version')+' behind and has no way to know it yet. '+other+' stays connected and keeps up with Frankfurt. Reconnect '+n+' to see the catch-up.'
case 'same':return 'Nothing changed while '+n+' was away, so nothing is transferred. It is still in sync.'
case 'catching':return n+' is back. It reads the Frankfurt inventory, finds a version newer than its own and fetches v'+s.ver+', checking every chunk.'+(p.kept?' The '+plural(p.kept,'chunk')+' staged before the cut are checked again and kept.':'')
case 'caught':{
const skipped=[]
for(let v=p.from+1;v<p.held;v++)if(!p.got.includes(v))skipped.push('v'+v)
return n+' went straight from v'+p.from+' to v'+p.held+'.'+(skipped.length?' '+skipped.join(' and ')+(skipped.length===1?' was':' were')+' never sent, because a peer only offers its current version.':'')+' Each chunk was checked, then the whole file, before it replaced v'+p.from+'.'
}
}
return ''
}
// Drawing: Frankfurt with the lighthouse and the two receiving islands. An
// island that is cut off has dark windows; a boat is a version on its way.
function scene(){
const P=EridianPlay,W=P.W,svg=$('pgrc-scene');if(!W||!svg)return
const wide=P.wide(),w=wide?640:380,h=206,m=w/2,fy=74,py=112,X={par:wide?70:48,lis:w-(wide?70:48)},said=['Frankfurt, with the lighthouse, holds v'+s.ver]
let g=W.waves(8,14,w-30,h-50,wide?9:6,17),top=''
for(const id of ['par','lis']){
const p=s.peers[id],off=s.off===id,x=X[id],dir=id==='par'?-1:1,x1=m+dir*46,x2=x-dir*38,y1=fy+12,y2=py+2,live=!off&&p.phase==='fetch'
g+=P.lane(off?'w-route-off':live?'w-route':'w-lane',x1,y1,x2,y2)
if(off){const cx=(x1+x2)/2,cy=(y1+y2)/2;g+='<circle cx="'+cx+'" cy="'+cy+'" r="7" fill="#fff" stroke="'+W.C.ink+'" stroke-width=".8"/><path d="M'+(cx-3)+' '+(cy-3)+'l6 6m0-6l-6 6" stroke="'+W.C.ink+'" stroke-width="1.400" stroke-linecap="round"/>'}
if(live){const t=.15+.7*p.staged/N;top+='<g class="w-bob">'+P.at(W.n(x1+(x2-x1)*t),W.n(y1+(y2-y1)*t+16),W.boat(),dir<0,wide?.9:.7)+'</g>'}
const state=off?'offline, v'+p.held:live?'fetching v'+p.target:p.phase==='read'?'reading':p.held<s.ver?'behind, v'+p.held:'in sync, v'+p.held
g+=W.server(x,py,{lit:!off,copy:true,look:id==='par'?0:1})+W.label(x,py+38,id.toUpperCase(),names[id],off?'w-quiet':p.held>=s.ver?'w-on':'','middle',state)
said.push(names[id]+' is '+state)
}
g+=W.island(m,fy,42)+W.house(m-12,fy-5,{lit:true,flag:true})+W.lighthouse(m+22,fy+3)+W.file(m+2,fy+16,1)+W.label(m,fy+46,'FRA','Frankfurt','w-on','middle','source, v'+s.ver)+top
P.set(svg,w,h,g,said.join('; ')+'.')
}
EridianPlay.onresize(scene)
function render(){
const behindOff=s.off&&s.peers[s.off].held<s.ver
const now=s.was?3:!s.off?0:behindOff?2:1
steps.forEach((li,i)=>{li.dataset.s=i<now?'done':i===now?'now':''})
for(const id of ['par','fra','lis']){
const el=map.querySelector('[data-id='+id+']'),p=s.peers[id],off=s.off===id
const held=p?p.held:s.ver
el.toggleAttribute('data-off',off)
el.querySelector('.pgrc-ver').textContent='v'+held
let state
if(!p)state='Source of truth'+DOT+'v'+s.ver
else if(off)state='Offline'+DOT+'holds v'+p.held+(p.staged?DOT+'v'+p.target+' staged '+p.staged+'/'+N:'')
else if(p.phase==='read')state='Reading inventory'
else if(p.phase==='fetch')state='Fetching v'+p.target+DOT+p.staged+'/'+N+' checked'
else state=p.held<s.ver?'Behind'+DOT+'holds v'+p.held:'In sync'+DOT+'v'+p.held
el.querySelector('.pgrc-state').textContent=state
const staging=p&&p.staged>0
el.querySelectorAll('.pgrc-chunks i').forEach((c,i)=>{c.dataset.c=staging?(i<p.staged?'staged':'wait'):''})
el.querySelectorAll('.pgrc-stops b').forEach((b,i)=>{
const v=i+1
b.dataset.v=v>s.ver?'':!p?(v===s.ver?'cur':'held'):v===p.held?'cur':v>p.held?'missing':p.got.includes(v)?'held':'skip'
})
}
map.querySelectorAll('.pgrc-link').forEach(l=>{
const id=l.dataset.for
l.dataset.l=s.off===id?'off':s.peers[id].phase==='fetch'?'live':''
})
const id=s.off||pick.value
pick.disabled=!!s.off
toggle.textContent=(s.off?'Reconnect ':'Disconnect ')+names[id]
edit.disabled=s.ver>=MAX
edit.textContent=s.ver>=MAX?'Edit limit reached':'Edit file in Frankfurt'
status.textContent=text()
tally.textContent='Chunks received'+DOT+'Paris '+s.peers.par.sent+DOT+'Lisbon '+s.peers.lis.sent+' ('+N+' per version)'
scene()
}
pick.onchange=()=>{if(!s.off){s.was=null;if(s.msg==='caught'||s.msg==='same')s.msg='start'}render()}
toggle.onclick=()=>{
if(s.off){
const p=s.peers[s.off]
s.was=s.off;s.off=null
p.from=p.held
p.kept=p.target===s.ver?p.staged:0
s.msg=p.held>=s.ver?'same':'catching'
}else{
s.off=pick.value;s.was=null
s.peers[s.off].phase='idle'
s.msg=s.peers[s.off].held<s.ver?'behind':'off'
if(s.peers[s.off].staged)s.msg='off'
}
run()
}
edit.onclick=()=>{
if(s.ver>=MAX)return
s.ver++
s.was=null
s.msg=s.off?'behind':'edit'
run()
if(s.ver>=MAX&&document.activeElement===edit)toggle.focus({preventScroll:true})
}
$('pgrc-reset').onclick=()=>{clearTimeout(timer);timer=null;fresh();pick.value='lis';render()}
fresh()
render()
})();

// ---- dns: two nameservers of one hosted domain ----
// Follows the product, so keep it in step with:
// - internal/nameserver/answer.go: a server answers from the copy it has
//   loaded. Nothing about the asking client changes the answer, so every
//   nameserver holding the same copy gives the same answer.
// - internal/nameserver/node.go syncDomain and doc.go: after a restart the
//   stored copy answers at once, also when it is older than the delivered
//   one, which is then fetched; a bad or missing new copy never replaces the
//   one in use; SERVFAIL only after the SOA expire time without contact.
// - internal/dnshost/zone.go nextSerial: each change gets the next serial;
//   an undo is a new change (internal/dnshost/changes.go, HistoryUndo).
// - internal/dnsrecords/desired.go: a zone's hostname holds the address of
//   every approved lookup of the zone; the zone's records are kept by
//   Eridian and locked in the editor.
// - api/v1/dns.go: DefaultSOAExpire (14 days) and DefaultDomainTTL (3600 s,
//   the TTL shown for www); api/v1/zone_dns.go: DefaultZoneDNSTTL (300 s,
//   the TTL of a zone's records).
// site/site_test.go TestDNSScenarioSources checks that these still hold.
// Which nameserver is asked, and asking the other one after a timeout, is
// the visitor's resolver, not Eridian.
(()=>{
const root=document.getElementById('pg-dns')
if(!root)return
const $=id=>root.querySelector('#'+id)
const TICK=650,DOT=' '+String.fromCharCode(183)+' ',ARROW=' '+String.fromCharCode(8594)+' '
const NS={ns1:{name:'ns1.example.net',city:'Frankfurt',code:'FRA',ip:'192.0.2.53'},ns2:{name:'ns2.example.net',city:'Amsterdam',code:'AMS',ip:'192.0.2.54'}}
const ADDRS=['203.0.113.10','203.0.113.20','203.0.113.30'],LOOKUPS=['198.51.100.21','198.51.100.22'],FIRST=2026122701
const other=id=>id==='ns1'?'ns2':'ns1'
const still=()=>document.body.classList.contains('pg-still')||matchMedia('(prefers-reduced-motion: reduce)').matches
const q=$('pgdns-q'),first=$('pgdns-first'),to=$('pgdns-to'),ask=$('pgdns-ask'),prev=$('pgdns-preview'),apply=$('pgdns-apply'),undo=$('pgdns-undo'),diff=$('pgdns-diff'),status=$('pgdns-status'),answer=$('pgdns-answer'),recs=$('pgdns-recs'),steps=[...$('pgdns-steps').children]
ADDRS.forEach(a=>to.add(new Option(a,a)))
let s,timer=null
function fresh(){
const copy=()=>({up:true,serial:FIRST,www:ADDRS[0],phase:''})
s={serial:FIRST,www:ADDRS[0],ctl:true,changes:[],ns:{ns1:copy(),ns2:copy()},last:null,preview:null,msg:'start',back:null,backFrom:0,did:{ask:false,off:false,change:false,back:false}}
}
// One delivery round: a running nameserver behind the controller's serial
// fetches the new copy (one tick on the way), then answers from it.
function step(){
let more=false
for(const id of ['ns1','ns2']){
const n=s.ns[id]
if(!n.up||!s.ctl||n.serial===s.serial){n.phase='';continue}
if(n.phase!=='fetch'){n.phase='fetch';more=true;continue}
n.serial=s.serial;n.www=s.www;n.phase=''
if(s.back===id){s.did.back=true;if(s.msg==='catching'||s.msg==='back-old'||s.msg==='ctl-on')s.msg='caught'}
}
return more
}
function run(){
if(still()){clearTimeout(timer);timer=null;while(step());render();return}
render()
if(!timer)timer=setTimeout(tick,TICK)
}
function tick(){
timer=null
if(still()){run();return}
const more=step()
render()
if(more)timer=setTimeout(tick,TICK)
}
const names=ids=>ids.map(id=>NS[id].name).join(' and ')
function said(){
const L=s.last
if(!L.by)return 'Neither nameserver answered. The resolver gives up and the visitor gets SERVFAIL: names in example.net do not resolve until a nameserver is back.'
const n=s.ns[L.by],o=s.ns[other(L.by)]
let t=(L.tried.length?NS[L.tried[0]].name+' is down and did not answer, so the resolver asked '+NS[L.by].name+'. ':NS[L.by].name+' answered. ')
if(L.q==='www'){
t+='www.example.net is '+L.www+', from its copy with serial '+L.serial+'.'
if(o.up)t+=o.serial===L.serial?' The other nameserver holds the same copy and would give the same answer.':' The other nameserver has serial '+o.serial+(o.www===L.www?', with the same address for www.':' and would say '+o.www+'.')
}else if(L.q==='cdn')t+='cdn.example.net belongs to a zone, so its record lists every lookup of the zone, the same list for every visitor. The browser connects to one of them, and that lookup sends the request on to an edge near the visitor that holds the file.'
else t+='These are the domain\'s nameservers, with their addresses from the domain itself (glue). They are what you enter at your registrar.'
return t
}
function text(){
const b=s.back,bn=b&&NS[b].name
switch(s.msg){
case 'start':return 'Both nameservers hold serial '+s.serial+' of example.net. Pick a question and press Ask.'
case 'asked':return said()
case 'down':return NS[s.down].name+' is down. It answers nothing but keeps its copy, serial '+s.ns[s.down].serial+', on its disk. Ask again: the resolver gets its answer from '+NS[other(s.down)].name+'.'
case 'both-down':return 'Both nameservers are down. Nothing answers for example.net now.'
case 'applied':case 'undone':{
const downs=['ns1','ns2'].filter(id=>!s.ns[id].up)
return (s.msg==='undone'?'The undo is saved as a new change, serial '+s.serial+': www points at '+s.www+' again. The history keeps both changes.':'Saved as serial '+s.serial+' on the controller: www points at '+s.www+'.')+(downs.length<2?' '+names(['ns1','ns2'].filter(id=>s.ns[id].up))+' '+(downs.length?'fetches':'fetch')+' the new copy.':'')+(downs.length?' '+names(downs)+(downs.length>1?' are':' is')+' down and '+(downs.length>1?'keep':'keeps')+' the copy '+(downs.length>1?'they have':'it has')+'.':'')
}
case 'same':return 'www already points at '+s.www+'. There is nothing to change.'
case 'catching':return bn+' is back. It answered from its stored copy, serial '+s.backFrom+', at once, and fetches serial '+s.serial+' from the controller.'
case 'caught':return bn+' answered from its stored copy, serial '+s.backFrom+', as soon as it was back, then fetched serial '+s.serial+'. Both nameservers give the same answer again.'
case 'back-same':return bn+' is back and answers from its stored copy, serial '+s.ns[b].serial+', which is the latest.'
case 'back-old':return bn+' is back and answers from its stored copy, serial '+s.backFrom+'. The controller is offline, so it cannot fetch serial '+s.serial+' yet: for now the two nameservers answer www differently.'
case 'ctl-off':return 'The controller is offline. The nameservers keep answering from their copies, and no record can be changed, because the console and API run on the controller. A nameserver stops answering for a domain only after 14 days without contact (the SOA expire time).'
case 'ctl-on':{const behind=['ns1','ns2'].filter(id=>s.ns[id].up&&s.ns[id].serial!==s.serial);return 'The controller is online again.'+(behind.length?' '+names(behind)+' '+(behind.length>1?'fetch':'fetches')+' serial '+s.serial+'.':' Every running nameserver already holds serial '+s.serial+'.')}
}
return ''
}
function answerText(){
const L=s.last
if(!L)return ';; Nothing asked yet.'
const qn={www:'www.example.net. IN A',cdn:'cdn.example.net. IN A',ns:'example.net. IN NS'}[L.q]
const out=[';; question  '+qn]
for(const id of L.tried)out.push(';; '+NS[id].name+' ('+NS[id].ip+'): no answer, timed out')
if(!L.by){out.push(';; no nameserver answered: the resolver returns SERVFAIL');return out.join('\n')}
out.push(';; '+NS[L.by].name+' ('+NS[L.by].ip+'): flags qr aa, serial '+L.serial)
if(L.q==='www')out.push('www.example.net.  3600  IN  A     '+L.www)
else if(L.q==='cdn')LOOKUPS.forEach(a=>out.push('cdn.example.net.  300   IN  A     '+a))
else{['ns1','ns2'].forEach(id=>out.push('example.net.      3600  IN  NS    '+NS[id].name+'.'));out.push(';; additional');['ns1','ns2'].forEach(id=>out.push(NS[id].name+'.  3600  IN  A  '+NS[id].ip))}
return out.join('\n')
}
function rows(){
const r=(n,t,v,ttl,note,hl)=>'<tr'+(hl?' class="pgdns-hl"':'')+'><td>'+n+'</td><td>'+t+'</td><td>'+v+(note?'<small>'+note+'</small>':'')+'</td><td class="num">'+ttl+'</td></tr>'
const p=s.preview
return r('@','NS','ns1.example.net.<br>ns2.example.net.',3600)+r('ns1','A',NS.ns1.ip,3600)+r('ns2','A',NS.ns2.ip,3600)
+r('www','A',p?p.from+ARROW+p.to:s.www,3600,p?'in the preview, not saved':'',!!p)+r('cdn','A',LOOKUPS.join('<br>'),300,'kept by zone cdn, locked')
}
// Drawing: the resolver's raft on the left, the two nameserver islands in
// the middle, the controller's lighthouse on the right. A paper on an
// island is its own copy; a boat on the controller's lane is a new copy on
// its way; the island that gave the last answer flies the flag.
function scene(){
const P=EridianPlay,W=P.W,svg=$('pgdns-scene');if(!W||!svg)return
const wide=P.wide(),w=wide?640:380,h=280,X=wide?{r:80,n:330,c:560}:{r:46,n:194,c:320},Y={ns1:60,ns2:190},ry=132,cy=126,L=s.last
const parts=[]
let g=W.waves(8,14,w-30,h-40,wide?9:6,23),top=''
for(const id of ['ns1','ns2']){
const n=s.ns[id],y=Y[id],x=X.n
const asked=L&&(L.by===id||L.tried.includes(id)),cls=!L?'w-lane':L.by===id?'w-route':L.tried.includes(id)?'w-route-off':'w-lane'
const x1=X.r+20,y1=ry-8,x2=x-36,y2=y+6
g+=P.lane(cls,x1,y1,x2,y2)
if(asked&&L.tried.includes(id)){const cx=(x1+x2)/2,c2=(y1+y2)/2;g+='<circle cx="'+W.n(cx)+'" cy="'+W.n(c2)+'" r="7" fill="#fff" stroke="'+W.C.ink+'" stroke-width=".8"/><path d="M'+W.n(cx-3)+' '+W.n(c2-3)+'l6 6m0-6l-6 6" stroke="'+W.C.ink+'" stroke-width="1.400" stroke-linecap="round"/>'}
const c1=X.c-30,d1=cy+2,c2x=x+36,d2=y+4,live=n.phase==='fetch'
g+=P.lane(!s.ctl||!n.up?'w-route-off':live?'w-route':'w-lane',c1,d1,c2x,d2)
if(live)top+='<g class="w-bob">'+P.at(W.n((c1+c2x)/2),W.n((d1+d2)/2+14),W.boat(),true,wide?.85:.7)+'</g>'
const flag=!!(L&&L.by===id&&n.up)
const state=!n.up?'down'+DOT+'serial '+n.serial:live?'fetching '+s.serial:'serial '+n.serial
g+=W.server(x,y,{lit:n.up,flag,copy:true,look:id==='ns1'?0:2})+W.label(x,y+38,id,NS[id].city,!n.up?'w-quiet':n.serial===s.serial?'w-on':'','middle',state)
parts.push(NS[id].name+' is '+(n.up?'running':'down')+' with serial '+n.serial+(live?', fetching serial '+s.serial:'')+(flag?', gave the last answer':''))
}
g+='<g'+(s.ctl?'':' opacity=".5"')+'>'+W.island(X.c,cy,30)+W.lighthouse(X.c,cy+4)+'</g>'+W.label(X.c,cy+40,'CONTROLLER',wide?'console and API':'',s.ctl?'':'w-quiet','middle',s.ctl?'online':'offline')
const wave=!!(L&&L.by)
g+='<g'+(wave?' class="w-hello"':'')+'>'+P.at(X.r,ry,W.visitor())+'</g>'+W.label(X.r,ry+28,'RESOLVER',wide?'visitor\'s DNS':'','','middle',L?(L.by?'answered':'SERVFAIL'):'')
g+=top
parts.unshift('The visitor\'s resolver'+(L?(L.by?' got its answer from '+NS[L.by].name:' got no answer'):' has not asked yet'))
parts.push('the controller is '+(s.ctl?'online':'offline')+' with serial '+s.serial)
P.set(svg,w,h,g,parts.join('; ')+'.')
}
EridianPlay.onresize(scene)
function render(){
const now=!s.did.ask?0:!s.did.off?1:!s.did.change?2:!s.did.back?3:4
steps.forEach((li,i)=>{li.dataset.s=i<now?'done':i===now?'now':''})
for(const id of ['ns1','ns2','ctl']){
const card=root.querySelector('[data-ns='+id+']'),sw=card.querySelector('[data-pgdns-switch]')
const on=id==='ctl'?s.ctl:s.ns[id].up
sw.setAttribute('aria-checked',String(on))
card.toggleAttribute('data-off',!on)
let serial,state
if(id==='ctl'){serial='serial '+s.serial;state=s.ctl?'Online'+DOT+'delivers each new copy':'Offline'+DOT+'no changes possible'}
else{
const n=s.ns[id]
serial='serial '+n.serial
state=!n.up?'Down'+DOT+'no answers':n.phase==='fetch'?'Answering serial '+n.serial+DOT+'fetching '+s.serial:n.serial!==s.serial?'Answering an older copy':'Answering'+DOT+'www '+n.www
}
card.querySelector('[data-pgdns-serial]').textContent=serial
card.querySelector('[data-pgdns-state]').textContent=state
}
recs.innerHTML=rows()
$('pgdns-serial').textContent='Serial '+s.serial+DOT+s.changes.length+(s.changes.length===1?' change':' changes')+' to undo'
prev.disabled=!s.ctl
apply.disabled=!s.ctl||!s.preview||s.preview.serial!==s.serial
undo.disabled=!s.ctl||!s.changes.length
to.disabled=!s.ctl
diff.textContent=!s.ctl?'The controller is offline: records cannot be changed.':s.preview?'Preview: changes 1 record set, www A '+s.preview.from+ARROW+s.preview.to+'. Adds 0, deletes 0. Applies only to serial '+s.preview.serial+'.':'Choose an address and preview the change.'
status.textContent=text()
answer.textContent=answerText()
scene()
}
ask.onclick=()=>{
const order=[first.value,other(first.value)],tried=[]
let by=null
for(const id of order){if(!s.ns[id].up){tried.push(id);continue}by=id;break}
s.last={q:q.value,tried,by,serial:by?s.ns[by].serial:0,www:by?s.ns[by].www:''}
s.did.ask=true
s.msg='asked'
render()
}
q.onchange=first.onchange=()=>render()
to.onchange=()=>{s.preview=null;render()}
prev.onclick=()=>{
if(!s.ctl)return
if(to.value===s.www){s.preview=null;s.msg='same'}
else s.preview={from:s.www,to:to.value,serial:s.serial}
render()
if(s.preview&&document.activeElement===prev)apply.focus({preventScroll:true})
}
function commit(www,msg){
s.www=www
s.serial++
s.preview=null
if(s.did.off&&(!s.ns.ns1.up||!s.ns.ns2.up))s.did.change=true
s.msg=msg
run()
}
apply.onclick=()=>{
const p=s.preview
if(!s.ctl||!p||p.serial!==s.serial)return
s.changes.push(p)
commit(p.to,'applied')
if(document.activeElement===apply)undo.focus({preventScroll:true})
}
undo.onclick=()=>{
if(!s.ctl||!s.changes.length)return
commit(s.changes.pop().from,'undone')
}
root.querySelectorAll('[data-pgdns-switch]').forEach(sw=>sw.onclick=()=>{
const id=sw.dataset.pgdnsSwitch
if(id==='ctl'){
s.ctl=!s.ctl
if(!s.ctl)s.preview=null
s.msg=s.ctl?'ctl-on':'ctl-off'
run()
return
}
const n=s.ns[id]
if(n.up){
n.up=false;n.phase=''
if(s.back===id)s.back=null
s.down=id;s.did.off=true
s.msg=s.ns[other(id)].up?'down':'both-down'
}else{
n.up=true
s.back=id;s.backFrom=n.serial
if(n.serial===s.serial){s.msg='back-same';if(s.did.change)s.did.back=true}
else s.msg=s.ctl?'catching':'back-old'
}
run()
})
$('pgdns-reset').onclick=()=>{clearTimeout(timer);timer=null;fresh();q.value='www';first.value='ns1';to.value=ADDRS[1];render()}
fresh()
to.value=ADDRS[1]
render()
})();
// ---- shell: experiment picker, reduced motion, way back home ----
(()=>{
const KEY='eridian.home'
const load=()=>{try{const s=JSON.parse(sessionStorage.getItem(KEY));return s&&typeof s==='object'?s:{}}catch(e){return {}}}
const save=part=>{try{sessionStorage.setItem(KEY,JSON.stringify(Object.assign(load(),part)))}catch(e){}}
const demos=[["routes", "Traffic routing", "Route traffic"], ["outage", "Site failover", "Lose a site"], ["conflict", "File conflicts", "Resolve a conflict"], ["cache", "Proxy cache", "Test proxy caching"], ["rollout", "Canary rollout", "Roll out a change"], ["storage", "Storage", "Compare storage"], ["reconnect", "Reconnection", "Reconnect a server"], ["dns", "Own nameservers", "Lose a nameserver"]]
const get=id=>document.getElementById(id),app=get('pg-app'),list=app.querySelector('.pg-list'),pick=get('pg-select'),motion=get('pg-motion'),media=matchMedia('(prefers-reduced-motion: reduce)')
const links=demos.map(([id,name],i)=>{
const a=document.createElement('a')
a.href='#play/'+id
a.innerHTML='<b>0'+(i+1)+'</b>'+name
list.append(a)
pick.add(new Option('0'+(i+1)+' / '+name,id))
return a
})
pick.onchange=()=>location.hash='play/'+pick.value
// Set the fragment directly: inside the one-file site preview the page is an
// iframe srcdoc, where following a "#..." link would leave the document.
app.addEventListener('click',e=>{
const a=e.target.closest&&e.target.closest('a[href^="#play/"]')
if(!a)return
e.preventDefault()
location.hash=a.getAttribute('href').slice(1)
})
const next=get('pg-next')
function show(moved){
const idx=Math.max(0,demos.findIndex(([id])=>location.hash==='#play/'+id))
const [id,,label]=demos[idx]
pick.value=id
links.forEach((a,i)=>{
if(i===idx)a.setAttribute('aria-current','page')
else a.removeAttribute('aria-current')
get('pg-screen-'+demos[i][0]).hidden=i!==idx
})
get('pg-heading').textContent=label
get('pg-count').textContent='Experiment 0'+(idx+1)+' / 0'+demos.length
document.title=label+' · Eridian Playground'
const after=demos[(idx+1)%demos.length]
next.href='#play/'+after[0]
next.textContent=(idx===demos.length-1?'Back to ':'Next · ')+after[1]+' →'
if(!moved)return
if(!list.contains(document.activeElement)&&document.activeElement!==pick)get('pg-heading').focus({preventScroll:true})
window.scrollTo(0,0)
}
// Reduced motion is shared with the homepage through the same stored state.
const stored=load().still
motion.checked=typeof stored==='boolean'?stored:media.matches
// "pg-still" is what the experiments read; "still" stops the shared drawing
// animations of ui.css.
const still=()=>{document.body.classList.toggle('still',motion.checked);return document.body.classList.toggle('pg-still',motion.checked)}
motion.onchange=()=>{save({still:motion.checked});still()}
media.addEventListener('change',()=>{motion.checked=media.matches;still()})
still()
// "Home" returns to the homepage as it was left (see assets/home.js).
document.querySelectorAll('[data-home]').forEach(a=>a.addEventListener('click',()=>save({back:true})))
window.addEventListener('hashchange',()=>show(true))
show(false)
// The keys under the drawings are made of the same parts as the drawings.
const W=EridianPlay.W
if(W){
const house='-27 -50 62 66',parts={lit:[house,()=>W.house(0,0,{lit:true})],dark:[house,()=>W.house(0,0,{lit:false})],flag:[house,()=>W.house(0,0,{lit:true,flag:true})],file:['-10 -17 21 21',()=>W.file(0,0,1)],boat:['-20 -31 42 43',()=>W.boat()],crate:['-12 -17 24 26',()=>W.crate(0,0,0,true)],old:['-12 -17 24 26',()=>'<g opacity=".45">'+W.crate(0,0)+'</g>']}
document.querySelectorAll('svg[data-key]').forEach(v=>{const k=parts[v.getAttribute('data-key')];if(k){v.setAttribute('viewBox',k[0]);v.innerHTML=k[1]()}})
}
})()

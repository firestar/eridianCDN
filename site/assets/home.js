// Eridian homepage: delivery map, sync, publish and console tours. Everything
// is simulated in the browser; nothing is requested from a server.
//
// The demo choices (visitor city, offline edge, file version, share members,
// publish switches, reduced motion, scroll position) are kept in
// sessionStorage under "eridian.home", so coming back from the playground
// (site/playground/, which sets "back") shows the page as it was left.
(function(){
var home=(function(){
var KEY='eridian.home',state=null;
function read(){try{var s=JSON.parse(sessionStorage.getItem(KEY));return s&&typeof s==='object'?s:{}}catch(e){return {}}}
state=read();
return{state:state,booting:true,read:read,
version:function(){var v=Math.floor(Number(state.version));return isFinite(v)&&v>=1?v:1},
save:function(part){for(var k in part)state[k]=part[k];try{sessionStorage.setItem(KEY,JSON.stringify(state))}catch(e){}}};
})();

// ---- Delivery map ----
(()=>{
const el=id=>document.getElementById(id),cities=[
['San Francisco','SFO',115,104,-7,31],['New York','NYC',212,99,0,-18],['São Paulo','GRU',267,227,37,6],['London','LHR',360,77,-16,-17],['Dubai','DXB',470,130,0,-19],['Cape Town','CPT',397,248,0,32],['Singapore','SIN',568,177,-22,29],['Tokyo','TYO',640,109,3,-19],['Sydney','SYD',662,248,0,32]]
const trips=[['Nairobi',434,183,5,4],['Chicago',185,96,1,0],['Lima',206,204,2,1],['Madrid',352,99,3,4],['Mumbai',506,142,4,6],['Auckland',709,254,8,6],['Seoul',614,105,7,6],['Vancouver',114,81,0,1]]
const circle=(x,y,r,c,b)=>'<circle cx="'+x+'" cy="'+y+'" r="'+r+'" fill="'+c+'" stroke="'+b+'" stroke-width="4"/>'
function arc(x,y,a,b){return 'M'+x+' '+y+' Q'+((x+a)/2+(Math.abs(a-x)<55?Math.abs(y-b)*.5:0))+' '+((y+b)/2-Math.min(75,Math.abs(a-x)*.48))+' '+a+' '+b}
el('links').innerHTML=[[0,1],[1,3],[1,2],[2,5],[3,4],[4,6],[6,7],[7,8],[6,8],[5,6]].map(([i,j])=>'<path d="'+arc(...cities[i].slice(2,4),...cities[j].slice(2,4))+'"/>').join('')
trips.forEach(([name],i)=>el('place').add(new Option(name,i)))
const saved=home.state
if(saved.city>0&&saved.city<trips.length)el('place').selectedIndex=saved.city
const pref=matchMedia('(prefers-reduced-motion: reduce)')
el('still-mode').checked=typeof saved.still==='boolean'?saved.still:pref.matches
el('still-mode').onchange=()=>{home.save({still:el('still-mode').checked});render(false)}
pref.addEventListener('change',()=>{el('still-mode').checked=pref.matches;render(false)})
let eligible=cities.map(c=>c[1])
let off=saved.off===true,frame,published=saved.atlas!==false,version=home.version()
function render(animate){
cancelAnimationFrame(frame)
home.save({city:el('place').selectedIndex,off})
const [place,x,y,primary,spare]=trips[el('place').selectedIndex]
const distance=i=>Math.hypot(cities[i][2]-x,cities[i][3]-y)
const [first,backup]=[...new Set([primary,spare,...cities.map((_,i)=>i).sort((i,j)=>distance(i)-distance(j))])].filter(i=>eligible.includes(cities[i][1]))
const idx=off?backup:first,[city,code,a,b]=cities[idx],route=el('route')
route.setAttribute('d',arc(a,b,x,y))
el('nodes').innerHTML=cities.map(([,tag,u,v,dx,dy],i)=>{
if(!eligible.includes(tag))return circle(u,v,5,'#fbf8ef','#91a6bb')
let down=off&&first===i
return circle(u,v,9,i===idx?'#234deb':'#fbf8ef',down?'#ba3816':'#112948')+(down?'<path stroke="#ba3816" stroke-width="3" d="M'+(u-5)+' '+(v-5)+'l10 10m0-10-10 10"/>':'')+'<text x="'+(u+dx)+'" y="'+(v+dy)+'" text-anchor="middle">'+tag+'</text>'}).join('')+circle(x,y,10,'#ff6026','#fbf8ef')
el('toggle').textContent=off?'Restore '+cities[first][1]:'Take '+cities[first][1]+' offline'
el('state').textContent=off?code+' fallback':code+' selected'
el('detail').textContent=city+' → '+place
document.body.classList.toggle('offline',off)
el('why').textContent=off?cities[first][0]+' is offline. '+city+' has a copy and takes over.':city+' is first in the demo route order among '+eligible.length+' servers with a copy.'
el('file').textContent='atlas.jpg  /  v'+version
el('play').disabled=el('toggle').disabled=!published
route.style.visibility=published?'visible':'hidden'
el('packet').style.display='none'
el('republish').hidden=published
if(!published){
el('state').textContent='Private file'
el('detail').textContent='No public route'
el('why').textContent='Sync keeps copies on your servers. Publish public/ to let visitors download it.'
return
}
if(animate) el('state').textContent='Sending v'+version+' from '+code
let start=performance.now(),packet=el('packet')
function tick(t){
let f=animate?(el('still-mode').checked?1:Math.min(1,Math.max(0,(t-start)/1350))):.47
let p=route.getPointAtLength(route.getTotalLength()*f)
packet.setAttribute('transform','translate('+p.x+' '+p.y+')')
packet.style.display=(!animate&&route.getTotalLength()<58)||f===1?'none':''
if(f===1)el('state').textContent='Delivered by '+code
else if(animate)frame=requestAnimationFrame(tick)
}
tick(start)
}
el('play').onclick=()=>render(true)
el('toggle').onclick=()=>{off=!off;render(true)}
el('place').onchange=()=>{off=false;render(true)}
window.addEventListener('atlas-members',e=>{eligible=e.detail;if(!home.booting)off=false;render(false)})
window.addEventListener('atlas-version',e=>{version=e.detail;render(false)})
window.addEventListener('atlas-public',e=>{published=e.detail;render(false)})
render(false)
})();

// ---- 01 Sync ----
(function(){
var root=document.getElementById('sync');
if(!root||root.getAttribute('data-v22s-ready'))return;
root.setAttribute('data-v22s-ready','1');
function $(id){return document.getElementById('v22s-'+id)}
var ch=String.fromCharCode,DOT=ch(183),TIMES=ch(215),DASH=ch(8212),ELL=ch(8230);
var servers=[['LHR','London',0],['SFO','San Francisco',.95],['NYC','New York',.4],['GRU','S'+ch(227)+'o Paulo',.8],['DXB','Dubai',.3],['CPT','Cape Town',.7],['SIN','Singapore',.6],['TYO','Tokyo',1.05],['SYD','Sydney',1.2]];
var sets={all:[0,1,2,3,4,5,6,7,8],five:[0,1,2,6,8],three:[0,2,6]};
var sizes=[12,13,12,14,13];
var pins=[[94,84],[214,70],[150,128],[250,122],[62,132],[178,52]];
var version=home.version(),setKey=Object.prototype.hasOwnProperty.call(sets,home.state.set)?home.state.set:'all';
$('set').value=setKey;
var members=sets[setKey].slice(),have=servers.map(function(){return version}),busy=false,frame=0,rows=[];
var reduce=window.matchMedia?window.matchMedia('(prefers-reduced-motion: reduce)'):{matches:false};
function size(){return sizes[(version-1)%sizes.length]}
function isMember(i){return members.indexOf(i)>-1}
function plural(n){return n+' server'+(n===1?'':'s')}

$('rows').innerHTML=servers.map(function(s){
return '<li class="v22s-row"><span class="v22s-code">'+s[0]+'</span><span class="v22s-city">'+s[1]+'</span><span class="v22s-track" aria-hidden="true"><span class="v22s-fill"></span></span><span class="v22s-state"></span><span class="v22s-chip"></span></li>'}).join('');
[].forEach.call($('rows').children,function(li){rows.push({li:li,fill:li.querySelector('.v22s-fill'),state:li.querySelector('.v22s-state'),chip:li.querySelector('.v22s-chip')})});

function paint(i,f){
var r=rows[i],on=isMember(i),done=on&&have[i]===version,recv=on&&!done&&f>0;
r.li.className='v22s-row'+(on?'':' v22s-off')+(recv?' v22s-recv':'');
r.fill.style.transform='scaleX('+(done?1:on?f:0)+')';
r.state.textContent=!on?'Not a member':done?(i===0?'Source':'In sync'):recv?'Receiving '+Math.round(f*100)+'%':'Waiting';
var chip=!on||!have[i]?DASH:'v'+have[i];
if(r.chip.textContent!==chip){
r.chip.textContent=chip;
r.chip.classList.remove('v22s-bump');
if(done&&i!==0&&!document.getElementById('still-mode').checked){void r.chip.offsetWidth;r.chip.classList.add('v22s-bump')}
}
r.chip.classList.toggle('v22s-now',done);
r.chip.setAttribute('aria-label',!on||!have[i]?'no copy':'version '+have[i]);
}
function thumb(){
var n=(version-1)%pins.length+1,h='<rect width="320" height="200" fill="#e3eafc"/><g stroke="#c3d0ee" stroke-dasharray="3 6"><path d="M0 66H320M0 134H320M106 0V200M212 0V200"/></g><path fill="#9ab3d2" d="M38 62 74 44 118 52 132 78 112 104 126 140 96 166 70 150 76 118 48 100ZM164 40 214 30 268 48 284 84 262 104 276 138 240 160 206 146 196 116 168 100 176 72Z"/>';
for(var i=0;i<n;i++)h+='<circle '+(i===n-1?'class="v22s-pin" ':'')+'cx="'+pins[i][0]+'" cy="'+pins[i][1]+'" r="'+(i===n-1?10:7)+'" fill="'+(i===n-1?'#ff6026':'#234deb')+'" stroke="#fff" stroke-width="3"/>';
h+='<rect x="244" y="164" width="64" height="26" rx="6" fill="#112948"/><text x="276" y="182" text-anchor="middle" fill="#fff" font-family="monospace" font-size="14" font-weight="bold">v'+version+'</text>';
$('thumb').innerHTML=h;
}
function cost(){
var s=size(),n=members.length,all=s*servers.length,mine=s*n,less=all-mine;
$('cost-note').textContent='Current version only: '+s+' MB '+TIMES+' the number of servers that keep a copy.';
$('all-mb').textContent=all+' MB';
$('mine-label').textContent=n===servers.length?'This share (all 9)':'This share ('+plural(n)+')';
$('mine-mb').textContent=mine+' MB';
$('mine-bar').style.width=(n/servers.length*100)+'%';
$('delta').textContent=less?less+' MB less':all+' MB';
$('delta-note').textContent=less?Math.round(less/all*100)+'% less disk than keeping v'+version+' on all 9 servers':'used by v'+version+' across all 9 servers';
}
function file(){
$('ver').textContent='v'+version;
$('sub').textContent=size()+' MB '+DOT+' saved on LHR, London';
thumb();
}
function lock(on){
busy=on;
$('change').setAttribute('aria-disabled',on?'true':'false');
$('change').textContent=on?'Syncing v'+version+ELL:'Change atlas.jpg';
$('set').disabled=on;
}
function where(){return members.length===servers.length?'all 9 servers':plural(members.length)}
function finish(announce){
lock(false);
$('status').textContent='atlas.jpg v'+version+' is on '+where()+'.';
root.setAttribute('data-atlas-version',version);
home.save({version:version,set:$('set').value});
if(!announce)window.dispatchEvent(new CustomEvent('atlas-members',{detail:members.map(i=>servers[i][0])}));
if(announce)window.dispatchEvent(new CustomEvent('atlas-version',{detail:version}));
}
function run(announce,settle){
var todo=members.filter(function(i){return have[i]!==version});
cancelAnimationFrame(frame);
servers.forEach(function(s,i){if(!isMember(i))have[i]=0;paint(i,0)});
cost();
if(!todo.length)return finish(announce);
if(document.getElementById('still-mode').checked){todo.forEach(function(i){have[i]=version;paint(i,1)});return finish(announce)}
lock(true);
var start=performance.now()+settle;
function tick(t){
var left=0;
todo.forEach(function(i){
if(have[i]===version)return;
var f=Math.max(0,Math.min(1,(t-start-servers[i][2]*900)/(900+servers[i][2]*500)));
if(f>=1)have[i]=version;else left++;
paint(i,f);
});
if(left)frame=requestAnimationFrame(tick);else finish(announce);
}
frame=requestAnimationFrame(tick);
}
$('change').addEventListener('click',function(){
if(busy)return;
version++;
have[0]=version;
file();
$('status').textContent='Saved v'+version+' on LHR. Sending it to '+plural(members.length-1)+ELL;
run(true,500);
});
$('set').addEventListener('change',function(){
if(busy)return;
members=(sets[this.value]||sets.all).slice();
$('status').textContent='Share now has '+plural(members.length)+'.';
run(false,150);
});
file();
run(false,0);
})();

// ---- 02 Publish ----
(function(){
var e22pRoot=document.getElementById('publish');
if(!e22pRoot||e22pRoot.getAttribute('data-e22p-ready'))return;
e22pRoot.setAttribute('data-e22p-ready','1');
var e22pFiles={
atlas:{on:home.state.atlas!==false,name:'atlas.jpg',url:'https://files.example.net/atlas.jpg'},
notes:{on:home.state.notes===true,name:'notes.txt',url:'https://notes.example.net/notes.txt'}
};
var e22pVersion=home.version(),e22pTested=Object.prototype.hasOwnProperty.call(e22pFiles,home.state.tested)?home.state.tested:null;
var e22pResult=e22pRoot.querySelector('[data-e22p-result]');
var e22pPic='<svg viewBox="0 0 108 92" aria-hidden="true"><rect width="108" height="92" rx="10" fill="#112948"/><path d="M8 42c12-15 26-17 36-8s20 6 28-3 18-8 28 1v32c-9 9-20 7-30 0s-22-5-32 4-20 2-30-7z" fill="#234deb"/><circle cx="70" cy="34" r="8" fill="#ff6026"/></svg>';
function e22pDraw(pop){
Object.keys(e22pFiles).forEach(function(key){
var file=e22pFiles[key],row=e22pRoot.querySelector('[data-e22p-file="'+key+'"]');
row.setAttribute('data-e22p-on',String(file.on));
row.querySelector('[data-e22p-switch]').setAttribute('aria-checked',String(file.on));
row.querySelector('[data-e22p-state]').textContent=file.on?'Synced · published':'Synced · private';
e22pRoot.querySelector('[data-e22p-test="'+key+'"]').setAttribute('aria-pressed',String(e22pTested===key));
});
e22pRoot.querySelector('[data-e22p-ver]').textContent='v'+e22pVersion;
e22pRoot.setAttribute('data-atlas-public',String(e22pFiles.atlas.on));
home.save({atlas:e22pFiles.atlas.on,notes:e22pFiles.notes.on,tested:e22pTested});
var html;
if(!e22pTested){
html='<div class="e22p-browser"><div class="e22p-bar"><i></i><i></i><i></i><span class="e22p-addr">https://</span></div><div class="e22p-view" data-e22p-kind="idle">Pick a URL above to see what a visitor gets.</div></div>';
}else{
var hit=e22pFiles[e22pTested],label=hit.name+(e22pTested==='atlas'?' v'+e22pVersion:'');
html='<div class="e22p-browser'+(pop?' e22p-pop':'')+'"><div class="e22p-bar"><i></i><i></i><i></i><span class="e22p-addr">'+hit.url+'</span></div>';
if(hit.on){
html+='<div class="e22p-view" data-e22p-kind="ok">'+(e22pTested==='atlas'?'<div class="e22p-pic">'+e22pPic+'<b>v'+e22pVersion+'</b></div>':'')+'<div><p class="e22p-code">200 OK</p><p class="e22p-why">The visitor receives <code>'+label+'</code>.</p></div></div></div>'+
'<ol class="e22p-trace"><li>A lookup answers 307 and redirects to an edge that holds the file.</li><li>That edge sends '+label+' from its own disk.</li></ol>';
}else{
html+='<div class="e22p-view" data-e22p-kind="no"><div><p class="e22p-code">404 Not Found</p><p class="e22p-why"><code>no zone route for this host and path</code></p></div></div></div>'+
'<ol class="e22p-trace"><li>No published service covers this address, so the lookup answers 404.</li><li>'+hit.name+' keeps syncing between your servers.</li></ol>';
}
}
e22pResult.innerHTML=html;
}
e22pRoot.addEventListener('click',function(event){
var target=event.target.closest?event.target.closest('button'):null;
if(!target||!e22pRoot.contains(target))return;
var key=target.getAttribute('data-e22p-switch');
if(key){
e22pFiles[key].on=!e22pFiles[key].on;
e22pDraw(e22pTested===key);
if(key==='atlas')window.dispatchEvent(new CustomEvent('atlas-public',{detail:e22pFiles.atlas.on}));
return;
}
key=target.getAttribute('data-e22p-test');
if(key){e22pTested=key;e22pDraw(true);}
});
window.addEventListener('atlas-version',function(event){
var next=Math.floor(Number(event.detail));
if(!isFinite(next)||next<1||next===e22pVersion)return;
e22pVersion=next;
e22pDraw(false);
});
e22pDraw(false);
})();

// ---- 03 Console tours ----
(function(){
var root=document.getElementById('console');
if(!root||root.getAttribute('data-eck-ready'))return;
root.setAttribute('data-eck-ready','1');
root.classList.add('eck-js');
var mq=window.matchMedia?window.matchMedia('(prefers-reduced-motion: reduce)'):null;
function still(){return document.getElementById('still-mode').checked}
function all(sel,el){return Array.prototype.slice.call((el||root).querySelectorAll(sel))}
var tabs=all('.eck-tab'),panels=tabs.map(function(t){return root.querySelector('#'+t.getAttribute('aria-controls'))}),tours=[];

function selectTour(i,focus){
  tabs.forEach(function(t,j){
    var on=j===i;
    t.setAttribute('aria-selected',on?'true':'false');
    t.tabIndex=on?0:-1;
    panels[j].hidden=!on;
  });
  if(focus)tabs[i].focus();
}
tabs.forEach(function(t,i){
  t.addEventListener('click',function(){selectTour(i,false)});
  t.addEventListener('keydown',function(e){
    var n=tabs.length,k=e.key,to=-1;
    if(k==='ArrowRight'||k==='ArrowDown')to=(i+1)%n;
    else if(k==='ArrowLeft'||k==='ArrowUp')to=(i+n-1)%n;
    else if(k==='Home')to=0;
    else if(k==='End')to=n-1;
    if(to>-1){e.preventDefault();selectTour(to,true)}
  });
});

panels.forEach(function(panel,i){
  var steps=all('.eck-step',panel),views=all('.eck-shot',panel),prev=panel.querySelector('.eck-prev'),next=panel.querySelector('.eck-next'),count=panel.querySelector('.eck-count'),cur=0,last=steps.length-1;
  function show(k){
    cur=k;
    steps.forEach(function(s,j){if(j===k)s.setAttribute('aria-current','step');else s.removeAttribute('aria-current')});
    views.forEach(function(v,j){v.hidden=j!==k});
    prev.disabled=k===0;
    count.textContent='Step '+(k+1)+' of '+steps.length+' \u00b7 '+steps[k].querySelector('strong').textContent;
    next.textContent=k<last?'Next \u2192':(i<panels.length-1?'Next tour: '+tabs[i+1].querySelector('strong').textContent+' \u2192':'Start over \u21ba');
  }
  steps.forEach(function(s,j){s.addEventListener('click',function(){show(j)})});
  prev.addEventListener('click',function(){if(cur>0)show(cur-1)});
  next.addEventListener('click',function(){
    if(cur<last){show(cur+1);return}
    var to=(i+1)%panels.length;
    tours[to](0);selectTour(to,true);
  });
  tours[i]=show;
  show(0);
});
selectTour(0,false);

all('.eck-zoom').forEach(function(b){
  var frame=b.closest('.eck-shot').querySelector('.eck-frame');
  b.addEventListener('click',function(){
    var on=!frame.classList.contains('eck-zoomed');
    frame.classList.toggle('eck-zoomed',on);
    b.setAttribute('aria-pressed',on?'true':'false');
    b.textContent=on?'Zoom out':'Zoom in';
    frame.scrollTop=0;frame.scrollLeft=0;
  });
});

function press(chips,on){chips.forEach(function(c){c.setAttribute('aria-pressed',c===on?'true':'false')})}

all('[data-eck-kind="backup"]').forEach(function(fig){
  var chips=all('.eck-chip',fig),terms=all('[data-eck-term]',fig);
  function pick(k){press(chips,chips[k]);terms.forEach(function(t,j){t.hidden=j!==k})}
  chips.forEach(function(c,k){c.addEventListener('click',function(){pick(k)})});
  pick(0);
});

all('[data-eck-kind="ask"]').forEach(function(fig){
  var chips=all('.eck-chip',fig),q=fig.querySelector('[data-eck-q]'),t=fig.querySelector('[data-eck-t]'),a=fig.querySelector('[data-eck-a]'),n=fig.querySelector('[data-eck-n]'),live=fig.querySelector('[data-eck-live]'),timer=0,base=n.textContent;
  chips.forEach(function(c){c.addEventListener('click',function(){
    var args=c.getAttribute('data-eck-args'),tool=c.getAttribute('data-eck-tool'),note=c.getAttribute('data-eck-note');
    press(chips,c);
    q.textContent=c.textContent;t.textContent=tool;n.textContent=(note?note+' ':'')+base;
    live.textContent='Read-only tool call '+tool+' with arguments '+args;
    clearInterval(timer);
    if(still()){a.textContent=args;return}
    var at=0;a.textContent='';
    timer=setInterval(function(){at+=2;a.textContent=args.slice(0,at);if(at>=args.length)clearInterval(timer)},16);
  })});
});

all('[data-eck-kind="approve"]').forEach(function(fig){
  var s1=fig.querySelector('[data-eck-s="1"]'),s2=fig.querySelector('[data-eck-s="2"]'),msg=fig.querySelector('[data-eck-msg]'),btn={};
  all('[data-eck-do]',fig).forEach(function(b){btn[b.getAttribute('data-eck-do')]=b});
  function set(state){
    s1.hidden=state==='idle';
    s2.hidden=state!=='applied';
    btn.preview.disabled=state!=='idle';
    btn.approve.disabled=btn.decline.disabled=state!=='preview';
    btn.reset.disabled=state==='idle';
    msg.setAttribute('data-eck-tone',state==='declined'||state==='idle'?'warn':'ok');
    msg.textContent=state==='idle'?'Nothing sent yet.':state==='preview'?'Simulated: preview returned with code mcf1.AbC123. Nothing has changed. Your call.':state==='applied'?'Simulated: applied once you approved. The code cannot be used again.':'Simulated: declined. Nothing changed, and the code expires unused.';
  }
  btn.preview.addEventListener('click',function(){set('preview');btn.approve.focus()});
  btn.approve.addEventListener('click',function(){set('applied');btn.reset.focus()});
  btn.decline.addEventListener('click',function(){set('declined');btn.reset.focus()});
  btn.reset.addEventListener('click',function(){set('idle');btn.preview.focus()});
  set('idle');
});
})();

// ---- Return from the playground ----
home.booting=false;
window.addEventListener('pagehide',function(){home.save({y:window.scrollY})});
if(home.state.back){
home.save({back:false});
if(!location.hash){
window.scrollTo(0,Number(home.state.y)||0);
var pg=document.getElementById('open-pg');
if(pg)pg.focus({preventScroll:true});
}
}
window.addEventListener('pageshow',function(e){
if(!e.persisted)return;
var s=home.read(),box=document.getElementById('still-mode');
if(typeof s.still==='boolean'&&box.checked!==s.still){box.checked=s.still;box.onchange()}
home.save({back:false});
});
})();

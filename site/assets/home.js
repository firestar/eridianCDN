// Eridian homepage: delivery world, sync, publish, uses and console tours.
// Everything is simulated in the browser; nothing is requested from a server.
// The drawings are built from the shared parts in assets/world.js.
//
// The demo choices (visitor city, offline edge, file version, share members,
// publish switches, chosen use, reduced motion, scroll position) are kept in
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

// Drawings only animate while they are on screen (class w-live, see ui.css).
(function(){
var scenes=document.querySelectorAll('.w-scene');
if(!('IntersectionObserver' in window)){[].forEach.call(scenes,function(s){s.classList.add('w-live')});return}
var io=new IntersectionObserver(function(es){es.forEach(function(e){e.target.classList.toggle('w-live',e.isIntersecting)})});
[].forEach.call(scenes,function(s){io.observe(s)});
})();

// ---- Delivery world ----
(()=>{
const W=window.EridianWorld,el=id=>document.getElementById(id),cities=[
['San Francisco','SFO',115,104,-7,31],['New York','NYC',212,99,0,-18],['São Paulo','GRU',267,227,37,6],['London','LHR',360,77,-16,-17],['Dubai','DXB',470,130,0,-19],['Cape Town','CPT',397,248,0,32],['Singapore','SIN',568,177,-22,29],['Tokyo','TYO',640,109,3,-19],['Sydney','SYD',662,248,0,32]]
const trips=[['Nairobi',434,183,5,4],['Chicago',185,96,1,0],['Lima',206,204,2,1],['Madrid',352,99,3,4],['Mumbai',506,142,4,6],['Auckland',709,254,8,6],['Seoul',614,105,7,6],['Vancouver',114,81,0,1]]
// Where things are drawn in the 1040 x 540 world. Islands keep the map
// position of their city (the land outline uses the same transform). A
// visitor next to a server is moved away from it along the true bearing,
// so that the raft and the island can both be read.
const at=cities.map(c=>[Math.round(c[2]*1.36+30),Math.round(c[3]*1.36+24)])
// The third value says where the visitor's name goes (above, below or to
// the right) and the fourth on which side of the raft a boat lands when
// its island is straight above or below, both chosen by hand so that
// names, islands and routes stay clear of each other.
const seat=[[716,318,'b',-1],[252,112,'a',1],[265,290,'b',1],[452,222,'b',1],[708,304,'b',1],[985,462,'b',1],[770,150,'a',-1],[132,92,'a',-1]]
const order=cities.map((_,i)=>i).sort((i,j)=>at[i][1]-at[j][1])
const lane=(i,j)=>{const [x,y]=at[i],[a,b]=at[j];return 'M'+x+' '+(y+12)+' Q'+(x+a)/2+' '+((y+b)/2+12-Math.min(34,Math.abs(a-x)*.16))+' '+a+' '+(b+12)}
el('links').innerHTML=W.waves(20,40,1000,440,22,11)+[[0,1],[1,3],[1,2],[2,5],[3,4],[4,6],[6,7],[7,8],[6,8],[5,6]].map(([i,j])=>'<path class="w-lane" d="'+lane(i,j)+'"/>').join('')
el('packet-in').innerHTML='<g class="w-bob">'+W.boat()+'</g>'
el('mini-dots').innerHTML=at.map(p=>'<circle cx="'+p[0]+'" cy="'+p[1]+'" r="16" fill="#0b1b26"/>').join('')
;[].forEach.call(document.querySelectorAll('#world-key [data-key]'),s=>{const k=s.getAttribute('data-key')
s.innerHTML=k==='file'?W.file(0,0,1.1):k==='boat'?W.boat():k==='visitor'?W.visitor():'<g transform="translate(2 -4) scale(.62)">'+W.house(0,0,{lit:k!=='dark',flag:k==='flag'})+'</g>'})
trips.forEach(([name],i)=>el('place').add(new Option(name,i)))
const saved=home.state
if(saved.city>0&&saved.city<trips.length)el('place').selectedIndex=saved.city
const pref=matchMedia('(prefers-reduced-motion: reduce)'),narrow=matchMedia('(max-width: 820px)'),tall=matchMedia('(max-width: 560px)')
el('still-mode').checked=typeof saved.still==='boolean'?saved.still:pref.matches
el('still-mode').onchange=()=>{home.save({still:el('still-mode').checked});render(false)}
pref.addEventListener('change',()=>{el('still-mode').checked=pref.matches;render(false)})
narrow.addEventListener('change',()=>render(false))
tall.addEventListener('change',()=>render(false))
let eligible=cities.map(c=>c[1])
let off=saved.off===true,frame,published=saved.atlas!==false,version=home.version(),shown=null
// On a narrow screen the drawing shows the part of the world this delivery
// happens in, large enough to read; the small locator shows where that is.
function view(pts){
let box=[0,16,1040,500]
if(narrow.matches){
const ratio=tall.matches?1:.6,xs=pts.map(p=>p[0]),ys=pts.map(p=>p[1])
const x0=Math.min(...xs)-96,x1=Math.max(...xs)+96,y0=Math.min(...ys)-96,y1=Math.max(...ys)+100
const w=Math.min(1040,Math.max(tall.matches?450:700,x1-x0,(y1-y0)/ratio)),h=Math.min(500,Math.max(w*ratio,y1-y0))
box=[Math.min(Math.max(0,(x0+x1-w)/2),1040-w),Math.min(Math.max(16,(y0+y1-h)/2),516-h),w,h].map(Math.round)
}
el('world').setAttribute('viewBox',box.join(' '))
el('world').classList.toggle('w-zoom',narrow.matches)
const f=el('mini-frame');f.setAttribute('x',box[0]+7);f.setAttribute('y',box[1]+7);f.setAttribute('width',box[2]-14);f.setAttribute('height',box[3]-14)
}
function render(animate){
cancelAnimationFrame(frame)
home.save({city:el('place').selectedIndex,off})
const ti=el('place').selectedIndex,[place,x,y,primary,spare]=trips[ti]
const distance=i=>Math.hypot(cities[i][2]-x,cities[i][3]-y)
const [first,backup]=[...new Set([primary,spare,...cities.map((_,i)=>i).sort((i,j)=>distance(i)-distance(j))])].filter(i=>eligible.includes(cities[i][1]))
const idx=off?backup:first,[city,code]=cities[idx],route=el('route'),still=el('still-mode').checked
const [vx,vy]=seat[ti],packet=el('packet'),visitor=el('visitor')
document.body.classList.toggle('still',still)
// A route leaves an island from its left or right shore (the house hides
// the far shore and the name sits below) and lands beside the raft, on
// the side that faces the island.
const path=i=>{const [a,b]=at[i],land=Math.abs(a-vx)<60?seat[ti][3]:a<vx?-1:1,u=vx+land*32,v=vy+8,shore=u<a?-1:1,p=a+shore*50,q=b+11,steep=Math.abs(u-p)<Math.abs(v-q)
return [p,q,(p+u)/2+(steep?shore*Math.min(26,Math.abs(v-q)*.25):0),(q+v)/2-(steep?0:Math.min(40,Math.abs(u-p)*.22)),u,v].map(Math.round)}
const draw=q=>'M'+q[0]+' '+q[1]+' Q'+q[2]+' '+q[3]+' '+q[4]+' '+q[5]
const to=path(idx),from=animate&&!still&&shown&&shown.ti===ti&&shown.idx!==idx&&published?shown.q:null
shown={ti,idx,q:to}
route.setAttribute('d',draw(to))
el('route-off').setAttribute('d',off&&published?draw(path(first)):'')
el('nodes').innerHTML=order.map(i=>{
const [name,tag]=cities[i],[u,v]=at[i],member=eligible.includes(tag),down=off&&first===i,serving=published&&i===idx
const state=down?'offline':serving?'serving':member?'':'no copy'
return '<g transform="translate('+u+' '+v+') scale(1.25)">'+W.server(0,0,{lit:!down,flag:serving,copy:member,dim:!member,look:i})+'</g>'+W.label(u,v+50,tag,name,serving?'w-on':member||down?'':'w-quiet','',state)}).join('')
const mode=seat[ti][2]
visitor.innerHTML='<g transform="translate('+vx+' '+vy+') scale(1.15)">'+W.visitor()+'</g>'+W.label(mode==='r'?vx+25:vx,mode==='a'?vy-58:mode==='r'?vy+9:vy+32,place,'visitor','',mode==='r'?'start':'')
visitor.setAttribute('class','')
view([seat[ti],at[first],at[backup]])
el('toggle').textContent=off?'Restore '+cities[first][1]:'Take '+cities[first][1]+' offline'
el('state').textContent=off?code+' fallback':code+' selected'
el('detail').textContent=city+' → '+place
document.body.classList.toggle('offline',off)
el('why').textContent=off?cities[first][0]+' is offline. '+city+' has a copy and takes over.':city+' is first in the demo route order among '+eligible.length+' servers with a copy.'
el('file').textContent='atlas.jpg  /  v'+version
el('play').disabled=el('toggle').disabled=!published
route.style.visibility=published?'visible':'hidden'
packet.style.display='none'
el('republish').hidden=published
if(!published){
el('state').textContent='Private file'
el('detail').textContent='No public route'
el('why').textContent='Sync keeps copies on your servers. Publish public/ to let visitors download it.'
el('world-d').textContent='atlas.jpg is private. No island serves it and the visitor in '+place+' has no route.'
return
}
el('world-d').textContent=(off?cities[first][0]+' ('+cities[first][1]+') is offline, its windows are dark. ':'')+city+' ('+code+') flies the flag and sends atlas.jpg v'+version+' by boat to the visitor in '+place+'. '+eligible.length+' of 9 islands hold a copy.'
if(animate) el('state').textContent='Sending v'+version+' from '+code
const side=to[4]<to[0]?' scale(-1 1)':''
let start=performance.now()+(from?520:0)
function tick(t){
// When the edge changes, the route swings over to the new island first.
if(from&&t<start){const k=Math.max(0,1-(start-t)/520),e=k*k*(3-2*k)
route.setAttribute('d',draw(to.map((v,i)=>from[i]+(v-from[i])*e)));frame=requestAnimationFrame(tick);return}
route.setAttribute('d',draw(to))
let f=animate?(still?1:Math.min(1,Math.max(0,(t-start)/1700))):.5,e=f*f*(3-2*f)
let p=route.getPointAtLength(route.getTotalLength()*e)
packet.setAttribute('transform','translate('+p.x.toFixed(1)+' '+p.y.toFixed(1)+')'+side)
packet.style.display=''
if(f===1){el('state').textContent='Delivered by '+code;visitor.setAttribute('class','w-hello')}
else if(animate)frame=requestAnimationFrame(tick)
}
tick(performance.now())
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
sketch(i,on,done,f);
}
function thumb(){
var n=(version-1)%pins.length+1,h='<rect width="320" height="200" fill="#e7f2f3"/><g stroke="#cfe3e6"><path d="M0 66H320M0 134H320M106 0V200M212 0V200"/></g><path fill="#a9d9be" stroke="#0b1b26" stroke-width="1.5" stroke-linejoin="round" d="M38 62 74 44 118 52 132 78 112 104 126 140 96 166 70 150 76 118 48 100ZM164 40 214 30 268 48 284 84 262 104 276 138 240 160 206 146 196 116 168 100 176 72Z"/>';
for(var i=0;i<n;i++)h+='<circle '+(i===n-1?'class="v22s-pin" ':'')+'cx="'+pins[i][0]+'" cy="'+pins[i][1]+'" r="'+(i===n-1?10:6)+'" fill="'+(i===n-1?'#f5b53f':'#0b1b26')+'" stroke="'+(i===n-1?'#0b1b26':'#fff')+'" stroke-width="'+(i===n-1?1.5:3)+'"/>';
h+='<rect x="244" y="164" width="64" height="26" rx="5" fill="#0b1b26"/><text x="276" y="182" text-anchor="middle" fill="#fff" font-family="monospace" font-size="14" font-weight="bold">v'+version+'</text>';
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
$('scene-t').textContent='Islands and boats: atlas.jpg v'+version+' has reached '+where()+' from the source island LHR. The table lists the same state for each server.';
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
// Drawing: one island per server and one boat per member, built from
// assets/world.js. It shows the same state as the table, which stays the
// precise record: a boat is as far along its lane as the row's progress.
var W=window.EridianWorld,scene=$('scene'),stage=document.createElementNS('http://www.w3.org/2000/svg','g'),narrowQ=window.matchMedia('(max-width: 560px)');
var wideSpots=[[320,178],[72,150],[188,74],[160,290],[458,258],[322,340],[578,190],[468,72],[540,335]];
var tallSpots=[[180,112],[92,236],[268,236],[92,356],[268,356],[92,476],[268,476],[92,596],[268,596]];
var spots=wideSpots,lanes=[],boats=[],isles=[],keys=[],lastF=[];
scene.appendChild(stage);
function build(){
var tall=narrowQ.matches,o=spots=tall?tallSpots:wideSpots,h='',back=servers.map(function(s,i){return i}).sort(function(a,b){return o[a][1]-o[b][1]});
scene.setAttribute('viewBox',tall?'0 0 360 666':'0 0 640 410');
scene.classList.toggle('w-zoom',tall);
h+=W.waves(10,20,tall?340:620,tall?630:380,tall?16:18,5)+'<g>';
servers.forEach(function(s,i){
if(!i){h+='<path/>';return}
var dx=o[i][0]-o[0][0],dy=o[i][1]-o[0][1],l=Math.hypot(dx,dy*2)||1,ux=dx/l,uy=dy*2/l;
// A lane ends at the member's left or right shore, where the boat moors
// clear of the house and the name.
var up=uy<-.2,a=up?o[0][0]+(dx<0?-46:46):o[0][0]+ux*46,b=up?o[0][1]+10:o[0][1]+10+uy*25,x=o[i][0]+(dx>40?-52:dx<-40?52:-52),y=o[i][1]+11;
if(tall){a=180+(dx<0?-14:14);b=o[0][1]+38;x=o[i][0]+(dx<0?50:-50);y=o[i][1]+12}
h+='<path class="w-lane" d="M'+W.n(a)+' '+W.n(b)+' Q'+W.n(tall?a:(a+x)/2)+' '+W.n(tall?y:(b+y)/2-18)+' '+W.n(x)+' '+W.n(y)+'"/>'});
h+='</g><g>'+back.map(function(i){return '<g data-isle="'+i+'"></g>'}).join('')+'</g><g>'+servers.map(function(){return '<g><g transform="scale(.72)"><g class="w-bob">'+W.boat()+'</g></g></g>'}).join('')+'</g>';
stage.innerHTML=h;
lanes=[].slice.call(stage.children[stage.children.length-3].children);
boats=[].slice.call(stage.lastChild.children);
isles=servers.map(function(s,i){return stage.querySelector('[data-isle="'+i+'"]')});
keys=[];
servers.forEach(function(s,i){paint(i,lastF[i]||0)});
}
function sketch(i,on,done,f){
lastF[i]=f;
if(!isles[i])return;
var key=[on,done,have[i],version].join(),x=spots[i][0],y=spots[i][1];
if(keys[i]!==key){
keys[i]=key;
isles[i].innerHTML=W.server(x,y,{lit:true,copy:on&&have[i]>0,dim:!on,look:i+1})+(i===0?W.label(x,y-73,servers[i][0]+' '+DOT+' source','v'+version):W.label(x,y+42,servers[i][0],!on?'not a member':done?'v'+have[i]:'v'+version+' arriving',on?'':'w-quiet'));
}
var boat=boats[i];
if(i===0||!on){boat.style.display='none';return}
var lane=lanes[i],p=lane.getPointAtLength(lane.getTotalLength()*(done?1:f*f*(3-2*f)));
boat.style.display='';
boat.setAttribute('transform','translate('+p.x.toFixed(1)+' '+p.y.toFixed(1)+')'+(spots[i][0]<spots[0][0]?' scale(-1 1)':''));
}
if(narrowQ.addEventListener)narrowQ.addEventListener('change',build);
build();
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
var e22pPic='<svg viewBox="0 0 108 92" aria-hidden="true"><rect x=".5" y=".5" width="107" height="91" rx="6" fill="#e7f2f3" stroke="#0b1b26"/><path d="M8 42c12-15 26-17 36-8s20 6 28-3 18-8 28 1v32c-9 9-20 7-30 0s-22-5-32 4-20 2-30-7z" fill="#a9d9be" stroke="#0b1b26" stroke-linejoin="round"/><circle cx="70" cy="34" r="8" fill="#f5b53f" stroke="#0b1b26"/></svg>';
// Drawing: one harbour per folder (assets/world.js). A published folder
// has its gate open. The visitor of the tested URL sails in and gets the
// file (200), or waits outside the closed gate (404). Side by side on a
// wide screen, one above the other on a phone.
var e22pW=window.EridianWorld,e22pScene=e22pRoot.querySelector('#e22p-scene'),e22pStage=document.createElementNS('http://www.w3.org/2000/svg','g'),e22pNarrow=window.matchMedia('(max-width: 560px)'),e22pAt={},e22pParts={};
e22pScene.appendChild(e22pStage);
function e22pBuild(){
var tall=e22pNarrow.matches,h=e22pW.waves(10,tall?20:170,tall?300:580,tall?500:90,tall?14:9,3);
e22pAt=tall?{atlas:[160,118],notes:[160,388]}:{atlas:[150,118],notes:[450,118]};
e22pScene.setAttribute('viewBox',tall?'0 0 320 540':'0 0 600 270');
Object.keys(e22pAt).forEach(function(key){h+='<g data-h="'+key+'"><g transform="translate('+e22pAt[key][0]+' '+e22pAt[key][1]+') scale(1.3)">'+e22pW.harbour(0,0)+'</g><g data-l></g></g>'});
h+='<g data-v><g transform="scale(1.15)"><g class="w-bob">'+e22pW.visitor()+'<g data-got>'+e22pW.file(11,-1,.9)+'</g></g></g></g><g data-r></g>';
e22pStage.innerHTML=h;
e22pParts={v:e22pStage.querySelector('[data-v]'),r:e22pStage.querySelector('[data-r]'),got:e22pStage.querySelector('[data-got]'),tall:tall};
}
function e22pSketch(){
Object.keys(e22pAt).forEach(function(key){
var g=e22pStage.querySelector('[data-h="'+key+'"]'),on=e22pFiles[key].on,at=e22pAt[key];
g.setAttribute('class',on?'w-open':'');
g.querySelector('[data-l]').innerHTML=e22pW.label(at[0],at[1]+126,key==='atlas'?'public/':'private/',on?'published, gate open':'private, gate closed',on?'w-on':'');
});
e22pRoot.querySelector('#e22p-scene-t').textContent='Two harbours, one for each folder. public/: '+(e22pFiles.atlas.on?'published, gate open':'private, gate closed')+'. private/: '+(e22pFiles.notes.on?'published, gate open':'private, gate closed')+'.'+(e22pTested?' The visitor of the tested URL '+(e22pFiles[e22pTested].on?'is inside the harbour and has the file (200 OK).':'waits outside the closed gate (404 Not Found).'):'');
var v=e22pParts.v;
if(!e22pTested){v.style.display='none';e22pParts.r.innerHTML='';return}
var x=e22pAt[e22pTested][0],y=e22pAt[e22pTested][1],ok=e22pFiles[e22pTested].on;
v.style.display='';
v.style.transform='translate('+(ok?x+6:x)+'px,'+(ok?y+22:y+90)+'px)';
v.setAttribute('class','e22p-boat'+(ok?' w-hello':''));
e22pParts.got.style.display=ok?'':'none';
var left=e22pTested==='notes'&&!e22pParts.tall;
e22pParts.r.innerHTML=e22pW.label(x+(left?-30:30),y+86,ok?'200 OK':'404 Not Found',ok?'has the file':'waits outside',ok?'w-on':'',left?'end':'start');
}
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
e22pSketch();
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
if(e22pNarrow.addEventListener)e22pNarrow.addEventListener('change',function(){e22pBuild();e22pSketch()});
e22pBuild();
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

// ---- Playground strip: one small drawing per experiment ----
(function(){
var W=window.EridianWorld,list=document.querySelectorAll('#pg-strip svg');
if(!W||!list.length)return;
function sea(){return W.ell(85,90,82,32,W.C.sea)}
function small(x,y,s,inner){return '<g transform="translate('+x+' '+y+') scale('+s+')">'+inner+'</g>'}
var draw=[
function(){return sea()+W.island(85,80,48)+W.tree(56,82,.8)+W.signpost(88,84)+W.tree(118,76,.7)},
function(){return sea()+W.island(85,80,54)+small(62,76,.74,W.house(0,0,{lit:false}))+small(108,84,.74,W.house(0,0,{lit:true,flag:true}))},
function(){return sea()+W.waves(24,70,110,34,5,3)+small(44,96,1,W.boat())+small(126,96,1,'<g transform="scale(-1 1)">'+W.boat()+'</g>')+W.buoy(85,100)},
function(){return sea()+W.island(85,80,54)+W.tree(48,82,.7)+W.house(76,76,{lit:true})+W.crate(112,86)+W.crate(122,81,0,true)+W.crate(112,86,9,true)},
function(){return sea()+W.island(85,80,50)+W.tree(118,78,.75)+W.house(82,78,{lit:true,flag:true})+W.bird(93,47)+W.tree(52,86,.6)},
function(){return sea()+W.island(85,80,54)+W.tree(48,80,.7)+[0,1,2].map(function(k){var p=W.P(88,78,(k-1)*18,(1-k)*3),s='';for(var z=0;z<=k;z++)s+=W.crate(p[0],p[1],z*9,(z+k)%2===1);return s}).join('')},
function(){return sea()+W.island(78,80,46)+W.tree(52,84,.7)+W.lighthouse(82,82)+small(142,100,.7,'<g transform="scale(-1 1)">'+W.boat()+'</g>')},
function(){return sea()+W.island(52,84,30)+small(50,80,.62,W.house(0,0,{lit:true,flag:true}))+W.file(68,94,.85)+W.island(120,78,30)+small(118,74,.62,W.house(0,0,{lit:true}))+W.file(136,88,.85)}
];
[].forEach.call(list,function(svg,i){if(draw[i])svg.innerHTML=draw[i]()});
})();
// ---- Host your DNS: the two nameservers of one domain ----
// A still picture of the true resting state: both nameservers hold the same
// copy (same serial) and either can answer; the resolver picks one; the
// controller (lighthouse) only delivers copies. The aria-label in index.html
// says the same. The playground's "Own nameservers" experiment moves it.
(function(){
var W=window.EridianWorld,svg=document.getElementById('hdns-scene');
if(!W||!svg)return;
var g=W.waves(10,14,570,250,9,41),R={x:76,y:140},C={x:512,y:136},N=[['ns1','Frankfurt',300,60,0],['ns2','Amsterdam',300,200,2]];
N.forEach(function(s){
g+='<path class="w-lane" d="M'+(R.x+20)+' '+(R.y-8)+'L'+(s[2]-36)+' '+(s[3]+6)+'"/>';
g+='<path class="w-lane" d="M'+(C.x-30)+' '+(C.y+2)+'L'+(s[2]+36)+' '+(s[3]+4)+'"/>';
});
N.forEach(function(s){g+=W.server(s[2],s[3],{lit:true,copy:true,look:s[4]})+W.label(s[2],s[3]+38,s[0],s[1],'w-on','middle','serial 2026122701')});
g+=W.island(C.x,C.y,30)+W.lighthouse(C.x,C.y+4)+W.label(C.x,C.y+40,'CONTROLLER','delivers copies','','middle','not asked');
g+='<g transform="translate('+R.x+' '+R.y+')">'+W.visitor()+'</g>'+W.label(R.x,R.y+28,'RESOLVER','visitor\'s DNS','','middle','asks either');
svg.innerHTML=g;
})();
// ---- What people put behind it: one recipe per use ----
// The recipes are written in index.html, so without this script all of them
// are listed one under another and the buttons stay disabled. Here the
// buttons choose the one recipe that is shown. The choice is in the address
// as #uses/<id> (each recipe has that id, so the address also works without
// this script) and is kept with the other demo choices. The section's
// data-site-mode="off" leaves out the use "site" (site delivery is not
// released): its button and recipe are hidden by home.css and never chosen.
(function(){
var sec=document.getElementById('uses');
if(!sec)return;
function all(s){return [].slice.call(sec.querySelectorAll(s))}
var siteOn=sec.getAttribute('data-site-mode')==='on';
var picks=all('[data-huse-pick]').filter(function(b){return siteOn||idOf(b)!=='site'});
var recipes=all('.huse-recipe'),grid=sec.querySelector('.huse-grid');
if(!picks.length||!grid)return;
function idOf(b){return b.getAttribute('data-huse-pick')}
function known(id){return picks.some(function(b){return idOf(b)===id})}
function fromHash(){var m=/^#uses\/([a-z]+)$/.exec(location.hash);return m&&known(m[1])?m[1]:''}
// A sample that is wider than its box scrolls sideways; it then takes
// keyboard focus so it can be scrolled without a mouse (as in the guide).
function samples(){
all('.huse-code pre').forEach(function(pre){
if(pre.scrollWidth>pre.clientWidth+1){pre.setAttribute('tabindex','0');pre.setAttribute('role','region');pre.setAttribute('aria-label','Sample, scrolls sideways')}
else{pre.removeAttribute('tabindex');pre.removeAttribute('role');pre.removeAttribute('aria-label')}
});
}
function show(id){
picks.forEach(function(b){b.setAttribute('aria-pressed',idOf(b)===id?'true':'false')});
recipes.forEach(function(r){r.hidden=r.getAttribute('data-huse')!==id});
samples();
}
// An address that names a recipe scrolls to it with the buttons in view.
function above(){sec.style.setProperty('--huse-above',(grid.offsetHeight+40)+'px');samples()}
function reveal(id){var r=document.getElementById('uses/'+id);if(r)r.scrollIntoView()}
sec.classList.add('huse-js');
picks.forEach(function(b){
b.disabled=false;
b.addEventListener('click',function(){
var id=idOf(b);
show(id);home.save({use:id});
try{history.replaceState(null,'','#uses/'+id)}catch(e){}
});
});
var linked=fromHash();
show(linked||(known(home.state.use)?home.state.use:idOf(picks[0])));
above();
window.addEventListener('resize',above);
if(linked){reveal(linked);window.addEventListener('load',function(){if(fromHash()===linked)reveal(linked)})}
window.addEventListener('hashchange',function(){var id=fromHash();if(id){show(id);home.save({use:id});reveal(id)}});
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

// Eridian "small world" drawing parts: isometric server islands, houses,
// boats that carry files, visitors and harbour gates, as SVG strings.
//
// Shared by the pages of the site (see site/README.md, "Design system").
// Every function returns markup for use inside an <svg>; nothing here reads
// the page or keeps state. Light comes from the upper left: tops are the
// lightest face, the left wall is lit and the right wall is in shade. Every
// solid has the same 0.8 ink outline. The palette is the one in ui.css:
// soft sea, a land green related to the emerald accent, emerald roofs, and
// one warm colour (amber) for lit windows, files and small signal marks.
(function(){
var C={ink:'#0b1b26',sea:'#e7f2f3',seaD:'#cfe3e6',shoal:'#f5fafa',shoalLine:'#a9c8cc',foam:'#ffffff',
stone:'#f0f3f2',cliffL:'#d6dfe2',cliffR:'#b3c2c8',grass:'#a9d9be',grassD:'#74b796',leaf:'#4fa27e',
wallL:'#ffffff',wallR:'#dbe4e8',roofL:'#23936f',roofR:'#075f42',door:'#365464',
lit:'#f5b53f',dark:'#5b6b76',acc:'#0a7a55',accL:'#2fa57c',wood:'#e6ebed',woodL:'#cbd5d9',woodR:'#a9b8bf',
hull:'#1c3442',hullL:'#4c6878',skin:'#fbeedd',shade:'rgba(11,27,38,.13)'};
var INK=' stroke="'+C.ink+'" stroke-width=".8" stroke-linejoin="round"';
function n(v){return String(Math.round(v*10)/10)}
// Isometric projection: sx runs down-right, sy down-left, z up.
function P(x,y,sx,sy,z){return [x+(sx-sy)*.866,y+(sx+sy)*.5-(z||0)]}
function pts(a){return a.map(function(p){return n(p[0])+','+n(p[1])}).join(' ')}
function poly(a,fill,extra){return '<polygon points="'+pts(a)+'" fill="'+fill+'"'+(extra===undefined?INK:extra)+'/>'}
function ell(x,y,rx,ry,fill,extra){return '<ellipse cx="'+n(x)+'" cy="'+n(y)+'" rx="'+n(rx)+'" ry="'+n(ry)+'" fill="'+fill+'"'+(extra||'')+'/>'}
function box(x,y,w,d,h,top,left,right,z){
z=z||0;var a=w/2,b=d/2;function g(sx,sy,zz){return P(x,y,sx,sy,zz)}
return poly([g(-a,b,z),g(a,b,z),g(a,b,z+h),g(-a,b,z+h)],left)+poly([g(a,b,z),g(a,-b,z),g(a,-b,z+h),g(a,b,z+h)],right)+poly([g(-a,b,z+h),g(a,b,z+h),g(a,-b,z+h),g(-a,-b,z+h)],top)}
// A rectangle on a wall that runs from grid point A to B, between heights z0 and z1.
function onWall(x,y,A,B,t0,t1,z0,z1,fill,extra){
function m(t){return [A[0]+(B[0]-A[0])*t,A[1]+(B[1]-A[1])*t]}var p=m(t0),q=m(t1);
return poly([P(x,y,p[0],p[1],z0),P(x,y,q[0],q[1],z0),P(x,y,q[0],q[1],z1),P(x,y,p[0],p[1],z1)],fill,extra===undefined?' stroke="'+C.ink+'" stroke-width=".5"':extra)}

// Island: a round plot of land standing in the sea. (x,y) is the centre of
// its top; rx its half width.
function island(x,y,rx,o){
o=o||{};var ry=rx/2,dep=o.dep||8;
return ell(x+5,y+dep+6,rx+8,ry+5,C.seaD)+ell(x,y+dep+1.5,rx+4,ry+2.5,C.foam)
+'<path d="M'+n(x-rx)+' '+n(y)+'A'+rx+' '+ry+' 0 0 0 '+n(x+rx)+' '+n(y)+'v'+dep+'A'+rx+' '+ry+' 0 0 1 '+n(x-rx)+' '+n(y+dep)+'z" fill="'+C.cliffL+'"'+INK+'/>'
+'<path d="M'+n(x)+' '+n(y+ry)+'A'+rx+' '+ry+' 0 0 0 '+n(x+rx)+' '+n(y)+'v'+dep+'A'+rx+' '+ry+' 0 0 1 '+n(x)+' '+n(y+ry+dep)+'z" fill="'+C.cliffR+'" opacity=".75"/>'
+ell(x,y,rx,ry,C.stone,INK)+ell(x,y+.6,rx-5,ry-2.5,C.grassD)+ell(x,y-.8,rx-5,ry-2.5,C.grass)}

function tree(x,y,s){s=s||1;
return ell(x+4*s,y+.5,6*s,2.2*s,C.shade)+'<path d="M'+n(x)+' '+n(y)+'v'+n(-7*s)+'" stroke="'+C.ink+'" stroke-width="1.2" stroke-linecap="round"/>'
+'<circle cx="'+n(x)+'" cy="'+n(y-12*s)+'" r="'+n(7*s)+'" fill="'+C.leaf+'"'+INK+'/><circle cx="'+n(x-2*s)+'" cy="'+n(y-14*s)+'" r="'+n(3.4*s)+'" fill="'+C.grass+'" opacity=".8"/>'}

// House: the server. o.lit: windows on (the server is online); with the
// lights off the walls are duller too, so the state does not rest on one
// colour. o.flag: an emerald pennant on the roof (this server is serving).
function house(x,y,o){
o=o||{};var a=14,b=11,h=19,rh=11,win=o.lit?C.lit:C.dark,s='';function g(sx,sy,z){return P(x,y,sx,sy,z)}
s+=poly([g(-a,b,0),g(a,b,0),[g(a,b,0)[0]+16,g(a,b,0)[1]+3],[g(a,-b,0)[0]+16,g(a,-b,0)[1]+3],g(a,-b,0)],C.shade,'');
s+=poly([g(-a,b,0),g(a,b,0),g(a,b,h),g(-a,b,h)],o.lit?C.wallL:'#e3e9ec');
s+=poly([g(a,b,0),g(a,-b,0),g(a,-b,h),g(a,0,h+rh),g(a,b,h)],o.lit?C.wallR:'#c2cdd3');
for(var r=0;r<2;r++)for(var c=0;c<3;c++)s+=onWall(x,y,[-a,b],[a,b],.12+c*.29,.3+c*.29,3.5+r*8,8.5+r*8,win);
s+=onWall(x,y,[a,b],[a,-b],.36,.64,0,10,C.door)+onWall(x,y,[a,b],[a,-b],.4,.6,14,19,win);
if(o.lit)s+='<path d="M'+pts([g(-a,b,0),g(a,b,0)]).replace(' ','L')+'" stroke="'+C.lit+'" stroke-width="2.4" stroke-linecap="round" opacity=".35" transform="translate(-2 3)"/>';
s+=poly([g(-a-2,b+2,h-1.5),g(a+2,b+2,h-1.5),g(a+2,0,h+rh),g(-a-2,0,h+rh)],C.roofL);
s+='<polyline points="'+pts([g(a+2,b+2,h-1.5),g(a+2,0,h+rh),g(a+2,-b-2,h-1.5)])+'" fill="none" stroke="'+C.roofR+'" stroke-width="2.2" stroke-linejoin="round" stroke-linecap="round"/>';
var p=g(-4,0,h+rh);
s+='<path d="M'+n(p[0])+' '+n(p[1])+'v-15" stroke="'+C.ink+'" stroke-width="1.1" stroke-linecap="round"/>';
if(o.flag)s+='<path class="w-flag" d="M'+n(p[0]+.6)+' '+n(p[1]-15)+'l11 3.6-11 3.6z" fill="'+C.acc+'"'+INK+'/>';
return s}

// File: a sheet of paper with a folded corner; (x,y) is the middle of its foot.
function file(x,y,s){s=s||1;
return '<g transform="translate('+n(x)+' '+n(y)+') scale('+s+')">'+ell(3,0,7,2.2,C.shade)
+'<path d="M-5-14h6.500l3.500 3.500v10.500h-10z" fill="'+C.foam+'"'+INK+'/><path d="M1.500-14v3.500h3.500" fill="none"'+INK+'/>'
+'<path d="M-2.800-7.500h5.600M-2.800-4.500h5.600" stroke="'+C.lit+'" stroke-width="1.700" stroke-linecap="round"/></g>'}

// Boat whose sail is the file it carries. Origin: middle of the waterline.
function boat(){
return ell(2,6,18,4.6,C.seaD)+'<path d="M0-3v-25" stroke="'+C.ink+'" stroke-width="1.200" stroke-linecap="round"/>'
+'<path d="M-1.200-27.500l-8 3 8 3z" fill="'+C.acc+'"'+INK+'/>'
+'<path d="M2.500-27h9.500l5 5v15.500h-14.500z" fill="'+C.foam+'"'+INK+'/><path d="M12-27v5h5" fill="none"'+INK+'/>'
+'<path d="M5.500-17.500h8.500M5.500-13.500h8.500M5.500-9.500h5.500" stroke="'+C.lit+'" stroke-width="1.800" stroke-linecap="round"/>'
+'<path d="M-16-3h32l-5 9h-22z" fill="'+C.hull+'"'+INK+'/><path d="M-15.500-2.600h31l-1.300 2.400h-28.400z" fill="'+C.hullL+'"/>'}

// Visitor: a person on a raft. The arm (class w-arm) is raised by adding
// class w-hello to an ancestor.
function visitor(){
return ell(3,6,17,5,C.seaD)+box(0,0,20,20,3,C.wood,C.woodL,C.woodR)
+'<rect x="-5.500" y="-21" width="11" height="17" rx="5.500" fill="'+C.lit+'"'+INK+'/>'
+'<circle cx="0" cy="-26" r="5.200" fill="'+C.skin+'"'+INK+'/>'
+'<path class="w-arm" d="M4.500-15.500l6.500 5" fill="none" stroke="'+C.ink+'" stroke-width="1.800" stroke-linecap="round" style="transform-origin:4.5px -15.5px"/>'}

// Label under an island or visitor: a code line, a quieter second line
// and, when there is something to say, a state line ("serving", "offline").
function label(x,y,first,second,cls,anchor,state){
return '<text class="w-label'+(cls?' '+cls:'')+'" x="'+n(x)+'" y="'+n(y)+'" text-anchor="'+(anchor||'middle')+'"><tspan class="w-code">'+first+'</tspan>'+(second?'<tspan class="w-city" x="'+n(x)+'" dy="1.25em">'+second+'</tspan>':'')+(state?'<tspan class="w-state" x="'+n(x)+'" dy="1.3em">'+state+'</tspan>':'')+'</text>'}

// Server island: island, house, trees and, when it holds a copy, the file.
// o: lit, flag, copy, dim (drawn fainter: not part of the share), and
// look (0, 1 or 2: where the trees stand, so islands are not all alike).
function server(x,y,o){
o=o||{};var k=(o.look||0)%3;
return '<g'+(o.dim?' opacity=".55"':'')+'>'+island(x,y,34)+(k===2?tree(x+17,y-9,.7):'')+(k===1?tree(x-25,y-2,.6):'')+house(x-3,y-4,o)+(k===2?'':tree(x-20,y+4,k===1?.75:.8))+(o.copy?file(x+19,y+9,1):'')+'</g>'}

function wave(x,y){return '<path d="M'+n(x)+' '+n(y)+'q3.500-3 7 0t7 0" fill="none" stroke="#fff" stroke-width="1.600" stroke-linecap="round"/>'}
function waves(x0,y0,w,h,k,seed){var s='',r=seed||7;function rnd(){r=(r*16807)%2147483647;return r/2147483647}
for(var i=0;i<k;i++)s+=wave(x0+rnd()*w,y0+rnd()*h);return s}

// Harbour: a quay with a warehouse for one folder, a basin behind two
// breakwaters and a gate across the entrance. The gate bar carries class
// w-bar; add class w-open to the returned group's parent to raise it.
// (x,y) is the middle of the basin.
function harbour(x,y,o){
o=o||{};var s=50,t=24,gap=24,q='';function g(sx,sy,z){return P(x,y,sx,sy,z)}
q+=poly([g(-s,-s,0),g(s,-s,0),g(s,s,0),g(-s,s,0)],C.seaD,'');
q+=box(g(-s+t/2,t/2,0)[0],g(-s+t/2,t/2,0)[1],t,2*s-t,5,C.grass,C.cliffL,C.cliffR);
q+=box(g(0,-s+t/2,0)[0],g(0,-s+t/2,0)[1],2*s,t,5,C.grass,C.cliffL,C.cliffR);
var hp=g(-s+17,-s+17,5);q+=tree(g(-s+12,6,5)[0],g(-s+12,6,5)[1],.8)+house(hp[0],hp[1],{lit:true})+file(g(16,-s+t-6,5)[0],g(16,-s+t-6,5)[1],1.15);
var wr=(2*s-t-gap);
q+=box(g(s-4,-s+t+wr/2,0)[0],g(s-4,-s+t+wr/2,0)[1],8,wr,6,C.stone,C.cliffL,C.cliffR);
q+=box(g(-s+t+wr/2,s-4,0)[0],g(-s+t+wr/2,s-4,0)[1],wr,8,6,C.stone,C.cliffL,C.cliffR);
var L=g(s-gap,s-4,6),R=g(s-4,s-gap,6),w=R[0]-L[0];
q+='<path d="M'+n(R[0])+' '+n(R[1])+'v-9" stroke="'+C.ink+'" stroke-width="2.400" stroke-linecap="round"/>';
q+='<g class="w-bar" style="transform-origin:'+n(L[0])+'px '+n(L[1]-7)+'px"><rect x="'+n(L[0])+'" y="'+n(L[1]-9)+'" width="'+n(w)+'" height="4" rx="1" fill="'+C.foam+'"'+INK+'/>'
+'<path d="M'+n(L[0]+w*.2)+' '+n(L[1]-9)+'h'+n(w*.2)+'v4h'+n(-w*.2)+'zM'+n(L[0]+w*.6)+' '+n(L[1]-9)+'h'+n(w*.2)+'v4h'+n(-w*.2)+'z" fill="'+C.ink+'"/></g>';
q+='<path d="M'+n(L[0])+' '+n(L[1])+'v-11" stroke="'+C.ink+'" stroke-width="2.400" stroke-linecap="round"/><circle class="w-lamp" cx="'+n(L[0])+'" cy="'+n(L[1]-12.5)+'" r="2.600" fill="'+C.dark+'"'+INK+'/>';
return q}

// ---- Props for the smaller drawings (the playground's seven experiments) ----

// Crate: one stored copy. paper: a white crate with an amber band.
function crate(x,y,z,paper){z=z||0;
return box(x,y,11,11,9,paper?C.foam:C.wood,paper?'#f3f6f7':C.woodL,paper?C.wallR:C.woodR,z)+(paper?onWall(x,y,[-5.5,5.5],[5.5,5.5],.15,.85,z+3.5,z+5.8,C.lit,''):'')}

// Signpost with three arms: the ways a request can go.
function signpost(x,y){
return ell(x+5,y+1,8,2.5,C.shade)+'<path d="M'+n(x)+' '+n(y)+'v-41" stroke="'+C.ink+'" stroke-width="1.600" stroke-linecap="round"/>'
+'<path d="M'+n(x+1)+' '+n(y-39)+'h17l5 4.500-5 4.500h-17z" fill="'+C.acc+'"'+INK+'/><path d="M'+n(x-1)+' '+n(y-28)+'h-15l-5 4.500 5 4.500h15z" fill="'+C.accL+'"'+INK+'/><path d="M'+n(x+1)+' '+n(y-17)+'h12l5 4.500-5 4.500h-12z" fill="'+C.lit+'"'+INK+'/>'}

// Lighthouse: what a server that was away steers back to.
function lighthouse(x,y){
return ell(x+10,y+2,15,4.5,C.shade)+poly([[x-9,y],[x+9,y],[x+6,y-42],[x-6,y-42]],C.foam)+poly([[x-8.1,y-12],[x+8.1,y-12],[x+7.4,y-22],[x-7.4,y-22]],C.acc)
+poly([[x,y],[x+9,y],[x+6,y-42],[x,y-42]],C.shade,'')+'<path d="M'+n(x-8)+' '+n(y-42)+'h16" stroke="'+C.ink+'" stroke-width="1.600" stroke-linecap="round"/>'
+'<circle cx="'+n(x)+'" cy="'+n(y-48)+'" r="12" fill="'+C.lit+'" opacity=".3"/><rect x="'+n(x-5)+'" y="'+n(y-53)+'" width="10" height="11" fill="'+C.lit+'"'+INK+'/>'+poly([[x-7.5,y-53],[x+7.5,y-53],[x,y-62]],C.roofR)}

// Bird: the canary of a canary rollout.
function bird(x,y){
return '<g transform="translate('+n(x)+' '+n(y)+')"><path d="M-6 0l-5-2.500 1 4z" fill="'+C.lit+'"'+INK+'/><ellipse cx="-1" cy="0" rx="6" ry="4.400" fill="'+C.lit+'"'+INK+'/><circle cx="4" cy="-3.400" r="3.600" fill="'+C.lit+'"'+INK+'/>'
+'<path d="M7.200-4l4 1.200-4 1.200z" fill="'+C.ink+'"/><circle cx="5" cy="-4.200" r=".800" fill="'+C.ink+'"/><path d="M-1 4.400v2.600M1.500 4.400v2.600" stroke="'+C.ink+'" stroke-width=".8"/></g>'}

// Buoy: a mark between two boats.
function buoy(x,y){
return '<g transform="translate('+n(x)+' '+n(y)+')">'+ell(1,4,9,3,C.seaD)+'<path d="M-6 3a6 7 0 0 1 12 0z" fill="'+C.acc+'"'+INK+'/><path d="M0-4v-12" stroke="'+C.ink+'" stroke-width="1.200"/><circle cx="0" cy="-18.500" r="3.200" fill="'+C.lit+'"'+INK+'/></g>'}

window.EridianWorld={C:C,P:P,n:n,poly:poly,ell:ell,box:box,onWall:onWall,island:island,tree:tree,house:house,file:file,boat:boat,visitor:visitor,label:label,server:server,wave:wave,waves:waves,harbour:harbour,crate:crate,signpost:signpost,lighthouse:lighthouse,bird:bird,buoy:buoy};
})();

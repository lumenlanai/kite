// 创作与开发切换的过场由 Worker 在 OffscreenCanvas 上绘制，
// 浏览器不支持把画布交给 Worker 时，同一份代码在主线程上画（modeTransition.ts 决定）。
//
// 开发 → 创作：
//   · tear（Canvas 2D，叠在页面副本上）：撕口、翻起的卷边（纸背 + 圆柱明暗）、卷边投在页面上的影子、纤维毛边；
//     撕开的那片区域画成底下那张新纸，所以副本本身不用每帧裁剪（不占主线程）。
//   · pad（Canvas 2D，在副本下面）：留在本子上的那道毛边。副本从 1.0 s 起被裁掉撕开的那块之后才露出来。
//   · crumple（WebGL，叠在副本上）：团纸时的折痕。揉皱的纸是许多平的小面，被直的脊与谷隔开（d-cone）：
//     这里用几十条有长度、两端渐隐的折痕线叠成高度场（每条是 |到线的距离| 的 V 形），各小面坡度不同，按固定光源算明暗；
//     一把一把攥紧时折痕分三批出现（大折痕 → 中 → 细）。
//   · ball（WebGL）：纸团。球面上同样用一组穿过球的平面当折痕（三维），绕斜轴自转，光源不动；轮廓是低频起伏，不是尖刺。
// 创作 → 开发：
//   · cloth（WebGL，叠在幕布副本上，连带下面的下摆）：少量宽窄不一（60–140 px）的余弦形低频褶（查表，一维纹理），按光照算明暗；
//     收起时上部褶往上堆、变密；极淡的织物噪点（值噪声，没有周期）；下摆有重量，跟着加速度滞后、摆动。
//   · gather（WebGL）：顶上堆起的那一条布。
// 所有时刻都是纯函数，按 t（毫秒）算；截帧时可以停在任意 t。

import { clamp, tearState, padEdge, rollLen, rollRadius, crumpleLevel, ballSpin, clothDepth, clothGather, hemLag, hemSway, rng, fibers, foldTable, type Fiber } from './modeTransitionGeom'

export type PaintDir = 'toCreate' | 'toDevelop'
export type Rgb = [number, number, number]
type AnyCanvas = OffscreenCanvas | HTMLCanvasElement
type Ctx2D = OffscreenCanvasRenderingContext2D | CanvasRenderingContext2D

export interface PaintInit {
  dir: PaintDir
  /** 视口 CSS 尺寸 */
  W: number
  H: number
  dpr: number
  dark: boolean
  /** 被撕那页的底色（开发页）/ 幕布底色（创作纸色），0–1 */
  pageBg: Rgb
  /** 撕开后露出的新纸颜色（与 .mt-paper 同值） */
  paper: Rgb
  /** 画布：toCreate 用 tear / pad / crumple / ball，toDevelop 用 cloth / gather；可以只给其中一部分（分到两个线程画）。尺寸由主线程定好 */
  canvases: Record<string, AnyCanvas>
  /** 交给绘制器的那一刻，离点下已经过了多少毫秒（真实时间）。绘制器用自己的 performance.now() 倒推起点。
   *  不用 performance.timeOrigin 对齐：它是各上下文各自取的墙钟，系统校时或睡眠唤醒后主线程与 Worker 会差出几百毫秒 */
  elapsed: number
}

// ───────────────────────── WebGL ─────────────────────────

const VS = 'attribute vec2 a;void main(){gl_Position=vec4(a,0.,1.);}'
const COMMON = `precision highp float;
uniform vec2 uRes;uniform vec2 uSize;
float h11(float p){p=fract(p*.1031);p*=p+33.33;p*=p+p;return fract(p);}
float h12(vec2 p){vec3 p3=fract(vec3(p.xyx)*.1031);p3+=dot(p3,p3.yzx+33.33);return fract((p3.x+p3.y)*p3.z);}
vec3 h31(float p){vec3 p3=fract(vec3(p)*vec3(.1031,.1030,.0973));p3+=dot(p3,p3.yzx+33.33);return fract((p3.xxy+p3.yzz)*p3.zyx);}
float vnoise(vec2 p){vec2 i=floor(p),f=fract(p);vec2 u=f*f*(3.-2.*f);
 return mix(mix(h12(i),h12(i+vec2(1.,0.)),u.x),mix(h12(i+vec2(0.,1.)),h12(i+vec2(1.,1.)),u.x),u.y);}
vec2 css(){return vec2(gl_FragCoord.x,uRes.y-gl_FragCoord.y)*(uSize/uRes);}
vec4 shadeOut(float s,float wMax,float bMax){float wa=clamp(s,0.,1.)*wMax;float ba=clamp(-s,0.,1.)*bMax;return vec4(vec3(wa),wa+ba*(1.-wa));}
`
// 团纸：折痕线叠成的高度场。第 i 条折痕：中心、方向、半长、深浅、是脊还是谷，都由 i 哈希出来（固定，每次一样）
const FS_CRUMPLE = COMMON + `uniform float uLevel;uniform float uDark;
void main(){vec2 p=css();vec2 c0=uSize*.5;float R=min(uSize.x,uSize.y);
 vec2 g=vec2(0.);float line=0.;
 for(int i=0;i<36;i++){float fi=float(i);
  float st=i<10?0.:(i<22?.35:.7);float w=clamp((uLevel-st)/.3,0.,1.);if(w<=0.)continue;
  vec3 r=h31(fi*7.13+.5);vec3 r2=h31(fi*3.71+9.2);
  vec2 c=c0+(r.xy-.5)*vec2(uSize.x,uSize.y)*.9;float th=r.z*3.14159;vec2 t=vec2(cos(th),sin(th));vec2 n=vec2(-t.y,t.x);
  float big=i<10?1.:(i<22?.6:.35);float L=R*(.25+.55*r2.x)*(i<10?1.4:1.);
  float d=dot(p-c,n);float s=dot(p-c,t);float fall=1.-smoothstep(L*.55,L,abs(s));
  float a=w*big*(.25+.2*r2.y)*fall;float sg=r2.z>.5?1.:-1.;
  g+=a*sign(d)*n*sg;
  line+=sg*a*exp(-abs(d)/(i<10?1.6:1.1));}
 vec3 N=normalize(vec3(-g,1.));vec3 Lt=normalize(vec3(-.45,-.55,.7));
 float sh=(dot(N,Lt)-Lt.z)*1.6+line*.9;
 float rr=length((p-c0)/(c0));
 sh-=uLevel*.22*smoothstep(.45,1.1,rr);
 gl_FragColor=shadeOut(sh,mix(.26,.12,uDark),mix(.46,.7,uDark));}`
// 纸团：球面；一组穿过球的平面当折痕，所在小面的法线各偏一边（平的折面，一面亮一面暗），脊上一道亮、谷里一道暗；
// 绕斜轴自转，光源固定；轮廓是低频起伏再叠小尺度的不规则凹凸（跟着自转走）；纸色就是被撕那页的颜色，深色下加一圈边缘光
// FS_BALL（着色器源码只用 ASCII，说明写在这里）：
//   揉皱纸是一块块平的小面，被短而直的脊、谷隔开：按方向分格，每格一个固定的朝向（大格 10 个、小格 22 个叠加）；
//   格与格的交界就是折痕，在 1.6 个像素内过渡，不出锯齿。循环里不用分支（软件渲染下编译快、各像素走同一条路）
//   折痕：大格交界是脊（亮）或谷（暗），小格交界只有一部分看得见、也更淡
//   纸团是哑光的纸：环境光足、亮面封顶在纸色本身（不发白），暗面不发黑，明暗靠一块块面的朝向来分
//   纸团颜色深（深色主题，或撕的本来就是深色页）时：略提亮、加一圈冷色边缘光，深底浅底上都看得清折面
const FS_BALL = COMMON + `uniform float uSpin;uniform vec3 uBase;uniform vec3 uInk;uniform float uDark;
mat3 rot(vec3 a,float t){float c=cos(t),s=sin(t),ic=1.-c;
 return mat3(c+a.x*a.x*ic,a.y*a.x*ic+a.z*s,a.z*a.x*ic-a.y*s, a.x*a.y*ic-a.z*s,c+a.y*a.y*ic,a.z*a.y*ic+a.x*s, a.x*a.z*ic+a.y*s,a.y*a.z*ic-a.x*s,c+a.z*a.z*ic);}
void main(){vec2 q=gl_FragCoord.xy/uRes*2.-1.;float ang=atan(q.y,q.x);float rr=length(q);
 float sa=ang+uSpin*.8;vec2 dir=vec2(cos(sa),sin(sa));
 float rs=.72*(1.+.05*sin(3.*ang+uSpin*.8)+.03*sin(5.*ang-uSpin*1.3+1.7)
  +.05*(vnoise(dir*2.6+5.)-.5)+.035*(vnoise(dir*6.5+11.)-.5)+.02*(vnoise(dir*14.+23.)-.5));
 float px=2./uRes.x;float al=smoothstep(rs+px,rs-px,rr);
 if(al<=0.){gl_FragColor=vec4(0.);return;}
 vec2 qq=q/rs;float z=sqrt(max(0.,1.-dot(qq,qq)));vec3 p=normalize(vec3(qq,z));
 vec3 ax=normalize(vec3(.35,1.,.2));mat3 R=rot(ax,uSpin);mat3 Ri=rot(ax,-uSpin);
 vec3 pr=R*p;
 float w=1.6*px/rs;
 float b1=-2.,b2=-2.,i1=0.,i2=0.;vec3 nb1=vec3(0.),nb2=vec3(0.);
 for(int i=0;i<10;i++){float fi=float(i);vec3 sd=normalize(h31(fi*7.13+.7)-.5);float d=dot(pr,sd);
  vec3 fn=normalize(sd+(h31(fi*3.71+9.2)-.5)*1.1);
  float g1=step(b1,d);float g2=step(b2,d)*(1.-g1);float g0=1.-g1-g2;
  b2=g1*b1+g2*d+g0*b2;i2=g1*i1+g2*fi+g0*i2;nb2=g1*nb1+g2*fn+g0*nb2;
  b1=mix(b1,d,g1);i1=mix(i1,fi,g1);nb1=mix(nb1,fn,g1);}
 float s1=-2.,s2=-2.,j1=0.,j2=0.;vec3 ns1=vec3(0.),ns2=vec3(0.);
 for(int i=0;i<22;i++){float fi=float(i);vec3 sd=normalize(h31(fi*4.57+2.3)-.5);float d=dot(pr,sd);
  vec3 fn=h31(fi*6.13+1.9)-.5;
  float g1=step(s1,d);float g2=step(s2,d)*(1.-g1);float g0=1.-g1-g2;
  s2=g1*s1+g2*d+g0*s2;j2=g1*j1+g2*fi+g0*j2;ns2=g1*ns1+g2*fn+g0*ns2;
  s1=mix(s1,d,g1);j1=mix(j1,fi,g1);ns1=mix(ns1,fn,g1);}
 float eb=b1-b2;float es=s1-s2;
 vec3 nb=mix(nb2,nb1,.5+.5*smoothstep(0.,w,eb));vec3 nsm=mix(ns2,ns1,.5+.5*smoothstep(0.,w,es));
 vec3 nr=normalize(pr*.5+nb*.55+nsm*.4);vec3 n=Ri*nr;
 float pb=h12(vec2(min(i1,i2),max(i1,i2))+.5);float ps=h12(vec2(min(j1,j2),max(j1,j2))+7.5);
 float line=(pb>.5?1.:-1.)*exp(-eb/(w*.9))+(ps>.55?1.:-1.)*step(.3,abs(ps-.5)*2.)*.55*exp(-es/(w*.8));
 float alb=.95+.07*h12(vec2(j1,i1)+3.3);
 vec3 L=normalize(vec3(-.45,.6,.66));float dif=max(dot(n,L),0.);
 float lit=(.6+.46*dif)*(.86+.14*z)*alb+clamp(line,-1.,1.)*.12;
 float dk=max(uDark,smoothstep(.35,.08,dot(uBase,vec3(.299,.587,.114))));
 float spec=pow(max(dot(reflect(-L,n),vec3(0.,0.,1.)),0.),14.)*mix(.1,.16,dk);
 float lat=asin(clamp(pr.y,-1.,1.));float lon=atan(pr.z,pr.x);
 float row=fract(lat*12.);float patch=step(.72,vnoise(vec2(lon*3.,lat*4.)+3.));
 float ink=smoothstep(.6,.66,row)*smoothstep(.82,.76,row)*patch*step(.5,h12(floor(vec2(lon*14.,lat*12.))));
 vec3 base=mix(uBase,vec3(.66,.72,.82),.1*dk);
 vec3 col=mix(base,uInk,ink*.12)*min(lit,1.02)+spec;
 float rim=pow(1.-z,2.2)*dk*(.35+.25*max(dot(n.xy,vec2(-.6,.8)),0.));
 col+=rim*vec3(.62,.68,.8);
 gl_FragColor=vec4(col*al,al);}`
// 布：一维查表取褶（高低、坡度），按光照算明暗 + 值噪声；mode 0 画幕布与下摆，mode 1 画顶上堆起的那一条
// FS_CLOTH（着色器源码只用 ASCII，说明写在这里）：
//   织物噪点：两层大尺度的浓淡（约 37 px 与 15 px），没有周期，也没有 8 px 以下的细纹（逐像素随机点在放大与深色下会被量成细纹）
//   深色布底色很暗，乘法明暗几乎看不出：深色改为整体略提亮、明暗随褶面连续变化（鼓起处与迎光的褶面更亮，背光处略暗）
const FS_CLOTH = COMMON + `uniform sampler2D uFold;uniform float uX0;uniform float uSpan;
uniform float uT;uniform float uH;uniform float uA;uniform float uG;uniform float uSway;uniform float uHem;uniform float uDark;uniform vec3 uPaper;uniform float uMode;
vec2 fold(float x){vec4 t=texture2D(uFold,vec2((x-uX0)/uSpan,.5));return vec2(t.r,t.g*2.-1.);}
void main(){vec2 p=css();float x=p.x,y=p.y;
 float top=uMode>.5?1.:exp(-y/170.);float s=1.+uG*top;
 float below=max(0.,y-uH);
 float xw=(x-uSize.x*.5)*s+uSize.x*.5+6.*sin(x/173.+uT/260.)*uA+uSway*pow(below/40.,1.5);
 vec2 f=fold(xw);
 float A=uA*(.75+.25*smoothstep(0.,uH,y))+uG*.3*top;
 float g=A*(uMode>.5?.26:.55)*f.y*s;
 float grain=((vnoise(p/37.+17.)-.5)*.03+(vnoise(p/15.+41.)-.5)*.014)*mix(1.,.6,uDark);
 float sh=-g*.62-(1.-f.x)*A*.06+grain;
 if(uMode>.5){
  float v=clamp(y/52.,0.,1.);float bulge=sin(3.14159*v);float yb=44.+9.*(1.-f.x)+5.*(vnoise(vec2(x/61.,3.))-.5);
  float edge=smoothstep(yb+.9,yb-.9,y);
  vec3 col=mix(uPaper*min(1.02,1.+sh*.4)*(.93+.07*bulge),uPaper+vec3(.03+.03*bulge+.2*sh),uDark);
  float shadow=(1.-edge)*.28*exp(-max(0.,y-yb)/6.);
  gl_FragColor=vec4(col*edge,edge)+vec4(0.,0.,0.,shadow)*(1.-edge);return;}
 if(y<=uH-2.){gl_FragColor=shadeOut(sh,mix(.26,.3,uDark),mix(.36,.6,uDark));return;}
 float yb=uH+24.+uHem+12.*(1.-f.x)*A;float edge=smoothstep(yb+.9,yb-.9,y);
 vec3 col=mix(uPaper*min(1.03,1.+sh*.35),uPaper+vec3(.12*max(sh,0.)),uDark);col*=1.-.12*smoothstep(yb-14.,yb,y);
 float seam=exp(-pow((y-(yb-9.))/1.4,2.));col*=1.-.06*seam;
 float shadow=(1.-edge)*.26*exp(-max(0.,y-yb)/7.);
 gl_FragColor=vec4(col*edge,edge)+vec4(0.,0.,0.,shadow)*(1.-edge);}`

type GlProg = { gl: WebGLRenderingContext; prog: WebGLProgram; u: (n: string) => WebGLUniformLocation | null }
function glProg(cv: AnyCanvas, fs: string): GlProg {
  const gl = (cv as HTMLCanvasElement).getContext('webgl', { premultipliedAlpha: true, alpha: true, antialias: false, preserveDrawingBuffer: false }) as WebGLRenderingContext | null
  if (!gl) throw new Error('webgl')
  const sh = (type: number, src: string) => {
    const s = gl.createShader(type)!
    gl.shaderSource(s, src)
    gl.compileShader(s)
    if (!gl.getShaderParameter(s, gl.COMPILE_STATUS)) throw new Error('shader: ' + gl.getShaderInfoLog(s))
    return s
  }
  const prog = gl.createProgram()!
  gl.attachShader(prog, sh(gl.VERTEX_SHADER, VS))
  gl.attachShader(prog, sh(gl.FRAGMENT_SHADER, fs))
  gl.linkProgram(prog)
  if (!gl.getProgramParameter(prog, gl.LINK_STATUS)) throw new Error('link: ' + gl.getProgramInfoLog(prog))
  gl.useProgram(prog)
  const buf = gl.createBuffer()
  gl.bindBuffer(gl.ARRAY_BUFFER, buf)
  gl.bufferData(gl.ARRAY_BUFFER, new Float32Array([-1, -1, 3, -1, -1, 3]), gl.STATIC_DRAW)
  const loc = gl.getAttribLocation(prog, 'a')
  gl.enableVertexAttribArray(loc)
  gl.vertexAttribPointer(loc, 2, gl.FLOAT, false, 0, 0)
  gl.viewport(0, 0, cv.width, cv.height)
  gl.clearColor(0, 0, 0, 0)
  const cache = new Map<string, WebGLUniformLocation | null>()
  const u = (n: string) => {
    if (!cache.has(n)) cache.set(n, gl.getUniformLocation(prog, n))
    return cache.get(n)!
  }
  gl.uniform2f(u('uRes'), cv.width, cv.height)
  return { gl, prog, u }
}
/**
 * 画完就把 WebGL 上下文还给浏览器：浏览器同时能活着的上下文有上限（常见 16 个），超了会把最老的强制作废。
 * 不显式释放的话，要等垃圾回收才收——来回切几十次模式，活着的上下文就一路涨上去。
 */
export function releaseGl(gl: WebGLRenderingContext | null | undefined): void {
  try {
    gl?.getExtension('WEBGL_lose_context')?.loseContext()
  } catch {
    // 上下文已经丢了就不用再丢
  }
}
function draw(p: GlProg) {
  p.gl.clear(p.gl.COLOR_BUFFER_BIT)
  p.gl.drawArrays(p.gl.TRIANGLES, 0, 3)
}

/** 预热：在一张很小的画布上把三段着色器各编译、画一次（浏览器会缓存编译结果，真正开播时不再卡在编译上） */
export function warmShaders(): void {
  if (typeof OffscreenCanvas !== 'function') return
  for (const fs of [FS_CRUMPLE, FS_BALL, FS_CLOTH]) {
    const p = glProg(new OffscreenCanvas(8, 8), fs)
    try {
      draw(p)
      p.gl.finish()
    } finally {
      releaseGl(p.gl)
    }
  }
}

// ───────────────────────── 绘制器 ─────────────────────────

const rgba = (c: Rgb, a: number, k = 1) => `rgba(${Math.round(clamp(c[0] * k, 0, 1) * 255)},${Math.round(clamp(c[1] * k, 0, 1) * 255)},${Math.round(clamp(c[2] * k, 0, 1) * 255)},${a})`
const mix = (a: Rgb, b: Rgb, k: number): Rgb => [a[0] + (b[0] - a[0]) * k, a[1] + (b[1] - a[1]) * k, a[2] + (b[2] - a[2]) * k]

export class Painter {
  private o: PaintInit
  private tear?: Ctx2D
  private pad?: Ctx2D
  private crumple?: GlProg
  private ball?: GlProg
  private cloth?: GlProg
  private gather?: GlProg
  private padFib: Fiber[] = []
  private lipFib: Fiber[] = []
  private tearDone = false
  private lastLevel = -1
  private back: Rgb
  private fiber: string
  private core: string
  private fiberShadow: string

  private start: number
  constructor(o: PaintInit) {
    this.o = o
    this.start = performance.now() - o.elapsed
    const c = o.canvases
    // 纸背比纸面浅一点（纸芯没有印刷与涂布）；深色页的纸背是更浅一档的深色
    this.back = mix(o.pageBg, [1, 0.995, 0.985], o.dark ? 0.16 : 0.5)
    this.fiber = o.dark ? 'rgba(214,221,232,' : 'rgba(255,255,255,'
    this.core = o.dark ? 'rgba(170,180,196,0.55)' : 'rgba(255,255,255,0.95)'
    this.fiberShadow = o.dark ? 'rgba(0,0,0,0.45)' : 'rgba(70,48,18,0.14)'
    if (c.tear) {
      this.tear = this.ctx2d(c.tear)
      this.lipFib = fibers(o.W, 29)
    }
    if (c.pad) {
      this.pad = this.ctx2d(c.pad)
      this.padFib = fibers(o.W, 11)
    }
    if (c.tear && !c.pad) this.padFib = fibers(o.W, 11)
    if (c.crumple) {
      this.crumple = glProg(c.crumple, FS_CRUMPLE)
      this.crumple.gl.uniform2f(this.crumple.u('uSize'), o.W, o.H)
      this.crumple.gl.uniform1f(this.crumple.u('uDark'), o.dark ? 1 : 0)
    }
    if (c.ball) {
      this.ball = glProg(c.ball, FS_BALL)
      this.ball.gl.uniform2f(this.ball.u('uSize'), 160, 160)
      // 纸团就是被撕的那页纸：颜色取那页的底色（深色下着色器里再略提亮、加边缘光）
      const base = o.pageBg
      const ink: Rgb = o.dark ? [0.62, 0.68, 0.78] : [0.45, 0.52, 0.62]
      this.ball.gl.uniform3f(this.ball.u('uBase'), ...base)
      this.ball.gl.uniform3f(this.ball.u('uInk'), ...ink)
      this.ball.gl.uniform1f(this.ball.u('uDark'), o.dark ? 1 : 0)
      // 先画一次（纸团此刻还不可见），第一次真正出场时不再现编译
      this.ball.gl.uniform1f(this.ball.u('uSpin'), 0)
      draw(this.ball)
    }
    if (c.cloth) this.cloth = this.clothProg(c.cloth, 0, o.H, 5, 60, 140)
    if (c.gather) this.gather = this.clothProg(c.gather, 1, 0, 17, 40, 130)
  }

  private ctx2d(cv: AnyCanvas): Ctx2D {
    const ctx = (cv as HTMLCanvasElement).getContext('2d') as Ctx2D | null
    if (!ctx) throw new Error('2d')
    ctx.setTransform(this.o.dpr, 0, 0, this.o.dpr, 0, 0)
    return ctx
  }
  private clothProg(cv: AnyCanvas, mode: number, h: number, seed: number, min: number, max: number): GlProg {
    const p = glProg(cv, FS_CLOTH)
    const gl = p.gl
    gl.uniform2f(p.u('uSize'), this.o.W, cv.height / (cv.width / this.o.W))
    gl.uniform1f(p.u('uMode'), mode)
    gl.uniform1f(p.u('uH'), h)
    const tab = foldTable(this.o.W, seed, min, max)
    const tex = gl.createTexture()
    gl.activeTexture(gl.TEXTURE0)
    gl.bindTexture(gl.TEXTURE_2D, tex)
    gl.texImage2D(gl.TEXTURE_2D, 0, gl.RGBA, tab.data.length / 4, 1, 0, gl.RGBA, gl.UNSIGNED_BYTE, tab.data)
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, gl.LINEAR)
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, gl.LINEAR)
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE)
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE)
    gl.uniform1i(p.u('uFold'), 0)
    gl.uniform1f(p.u('uX0'), tab.x0)
    gl.uniform1f(p.u('uSpan'), tab.span)
    gl.uniform1f(p.u('uDark'), this.o.dark ? 1 : 0)
    gl.uniform3f(p.u('uPaper'), ...this.o.pageBg)
    return p
  }

  /** 这一次过场用到的 WebGL 上下文全部释放；之后不能再画。 */
  dispose() {
    for (const p of [this.crumple, this.ball, this.cloth, this.gather]) releaseGl(p?.gl)
    this.crumple = this.ball = this.cloth = this.gather = undefined
  }

  /** 起点往前挪 ms 毫秒（Worker 收到 init 时正忙，起点算晚了） */
  adjust(ms: number) {
    this.start -= ms
  }

  /** 当前过场时刻（毫秒） */
  now(): number {
    return performance.now() - this.start
  }

  /** 画 t 时刻；返回是否还要继续画下一帧。 */
  frame(t: number): boolean {
    if (this.o.dir === 'toCreate') {
      if ((this.tear || this.pad) && !this.tearDone) {
        const tt = Math.min(t, 1000)
        if (this.tear) this.paintTear(tt, t < 1000)
        if (this.pad) this.paintPad(tt)
        this.tearDone = t >= 1000
      }
      const lv = crumpleLevel(t)
      if (this.crumple && Math.abs(lv - this.lastLevel) > 0.004) {
        this.crumple.gl.uniform1f(this.crumple.u('uLevel'), lv)
        draw(this.crumple)
        this.lastLevel = lv
      }
      if (this.ball && t >= 1330 && t <= 2010) {
        this.ball.gl.uniform1f(this.ball.u('uSpin'), ballSpin(t))
        draw(this.ball)
      }
      return t < 2010
    }
    for (const p of [this.cloth, this.gather]) {
      if (!p) continue
      const gl = p.gl
      gl.uniform1f(p.u('uT'), t)
      gl.uniform1f(p.u('uA'), clothDepth(t))
      gl.uniform1f(p.u('uG'), p === this.gather ? 0.2 + 0.35 * clamp((t - 600) / 950, 0, 1) : clothGather(t))
      gl.uniform1f(p.u('uSway'), hemSway(t))
      gl.uniform1f(p.u('uHem'), hemLag(t))
      if (p === this.cloth || t >= 560) draw(p)
    }
    return t < 1810
  }

  /** 沿撕口方向的一条折线（xs 上取 y） */
  private path(ctx: Ctx2D, xs: number[], ys: (i: number) => number, back = false) {
    if (!back) xs.forEach((x, i) => (i ? ctx.lineTo(x, ys(i)) : ctx.moveTo(x, ys(i))))
    else for (let i = xs.length - 1; i >= 0; i--) ctx.lineTo(xs[i], ys(i))
  }

  /** 撕口、翻起的卷边、影子与毛边。reveal：撕开的那块画成新纸（1.0 s 之前副本还没裁，要盖住） */
  private paintTear(t: number, reveal: boolean) {
    const ctx = this.tear!
    const { W, H } = this.o
    const { p } = tearState(t)
    const xTip = Math.min(p, 1) * W
    ctx.clearRect(0, 0, W, H)
    if (xTip <= 0.5) return
    const xs: number[] = []
    for (let x = 0; x < xTip; x += 3) xs.push(x)
    xs.push(xTip)
    const L = xs.map((x) => rollLen(x, W, H, t))
    const R = L.map(rollRadius)
    const top = xs.map((_, i) => Math.max(padEdge(xs[i]), L[i] - 2 * R[i]))

    if (reveal) {
      // 露出的新纸：上沿是本子上留下的毛边，下沿是卷边
      ctx.beginPath()
      this.path(ctx, xs, (i) => padEdge(xs[i]))
      this.path(ctx, xs, (i) => top[i] + 0.8, true)
      ctx.closePath()
      ctx.fillStyle = rgba(this.o.paper, 1)
      ctx.fill()
      // 卷边鼓起来挡光：靠近卷边的那条新纸略暗。顺着卷边分 14 条带子，越近越暗。
      // 每条带子直接填算好的不透明颜色、一层盖一层（从远到近），不叠半透明：8 位颜色每叠一层都会多掉一级，
      // 深色纸本来只有 18 级亮度，叠 14 层就成了黑缝。带子都盖到卷边为止，所以带子之间没有竖缝。
      const aoLen = xs.map((_, i) => 10 + R[i] * 0.9)
      const aoCol: Rgb = this.o.dark ? [0, 0, 0] : [60 / 255, 40 / 255, 15 / 255]
      const aoMax = this.o.dark ? 0.12 : 0.11
      for (let j = 0; j < 14; j++) {
        const f0 = j / 14
        const fm = (j + 0.5) / 14
        ctx.beginPath()
        this.path(ctx, xs, (i) => Math.max(padEdge(xs[i]), top[i] - (1 - f0) * aoLen[i]))
        this.path(ctx, xs, (i) => top[i] + 0.5, true)
        ctx.closePath()
        ctx.fillStyle = rgba(mix(this.o.paper, aoCol, aoMax * fm * fm), 1)
        ctx.fill()
      }
      this.fringe(ctx, this.padFib, xTip, (x) => padEdge(x))
    }

    // 卷边：纸背朝外的圆柱，分 32 条顺着卷边的带子画（上沿翻折处最亮，转到下面贴着页面那侧最暗），不用竖切片
    const K = 32
    for (let j = 0; j < K; j++) {
      const v0 = j / K
      const v1 = Math.min(1, (j + 1) / K + 0.012)
      const vm = (j + 0.5) / K
      // 圆柱上的位置 → 朝向光的程度：v=0 在顶上（朝上、迎光），v=1 在底下（背光）
      const k = 0.74 + 0.3 * Math.pow(0.5 + 0.5 * Math.cos(Math.PI * vm), 0.85)
      ctx.beginPath()
      this.path(ctx, xs, (i) => top[i] + v0 * (L[i] - top[i]))
      this.path(ctx, xs, (i) => top[i] + v1 * (L[i] - top[i]), true)
      ctx.closePath()
      ctx.fillStyle = rgba(this.back, 1, k)
      ctx.fill()
    }
    // 翻折处一道高光
    ctx.beginPath()
    this.path(ctx, xs, (i) => top[i] + 0.7 + R[i] * 0.08)
    ctx.strokeStyle = this.o.dark ? 'rgba(255,255,255,0.14)' : 'rgba(255,255,255,0.8)'
    ctx.lineWidth = 1
    ctx.stroke()
    // 卷边投在页面上的影子：顺着卷边分 16 条带子往下，越往下越淡；卷得越高（越靠左）影子越宽越深
    const shLen = xs.map((_, i) => 5 + R[i] * 1.1)
    const shA = (this.o.dark ? 0.42 : 0.2) * Math.min(1, 0.55 + R[0] / 60)
    for (let j = 0; j < 16; j++) {
      const f0 = j / 16
      const f1 = (j + 1) / 16
      ctx.beginPath()
      this.path(ctx, xs, (i) => L[i] - 0.5)
      this.path(ctx, xs, (i) => L[i] + f1 * shLen[i], true)
      ctx.closePath()
      const a = shA * (Math.pow(1 - f0, 2.2) - Math.pow(1 - f1, 2.2))
      ctx.fillStyle = `rgba(20,14,6,${a.toFixed(3)})`
      ctx.fill()
    }
    // 卷边的边缘：撕下来那片的毛边（纸芯比纸面浅，先一道浅色芯，再是纤维）
    this.fringe(ctx, this.lipFib, xTip, (x) => rollLen(x, W, H, t), (x) => rollLen(x, W, H, t) > 2.5)
    // 撕口尖端：还连着的几根纤维被拉长、跨在缝上
    if (p < 1 && xTip > 8) {
      const r = rng(Math.floor(t / 90) + 3)
      ctx.beginPath()
      for (let k = 0; k < 7; k++) {
        const x = xTip - 2 - r() * 16
        const y0 = padEdge(x)
        const y1 = Math.max(y0 + 1.5, rollLen(x, W, H, t) - 2 * rollRadius(rollLen(x, W, H, t)))
        ctx.moveTo(x, y0)
        ctx.quadraticCurveTo(x - 2 + r() * 4, (y0 + y1) / 2, x - 1 + r() * 2, y1)
      }
      ctx.strokeStyle = this.fiber + '0.7)'
      ctx.lineWidth = 0.45
      ctx.stroke()
    }
  }

  /** 本子上留下的那道毛边（副本裁开后从缝里看到） */
  private paintPad(t: number) {
    const ctx = this.pad!
    const { W } = this.o
    const { p } = tearState(t)
    const xTip = Math.min(p, 1) * W
    ctx.clearRect(0, 0, W, 40)
    if (xTip <= 0.5) return
    ctx.beginPath()
    ctx.moveTo(0, 0)
    ctx.lineTo(xTip, 0)
    for (let x = xTip; x >= 0; x -= 3) ctx.lineTo(x, padEdge(x))
    ctx.closePath()
    ctx.fillStyle = rgba(this.o.pageBg, 1)
    ctx.fill()
    this.fringe(ctx, this.padFib, xTip, padEdge)
  }

  /** 纤维毛边：沿边一道浅色纸芯，再是长短不一、方向各偏的纤维，纤维下一道淡影 */
  private fringe(ctx: Ctx2D, fib: Fiber[], xTip: number, edge: (x: number) => number, on?: (x: number) => boolean) {
    const coreP = new Path2D()
    const shadow = new Path2D()
    const buckets = [new Path2D(), new Path2D(), new Path2D()]
    let open = false
    for (let x = 0; x <= xTip; x += 3) {
      if (on && !on(x)) {
        open = false
        continue
      }
      const y = edge(x) + 0.5
      if (open) coreP.lineTo(x, y)
      else coreP.moveTo(x, y)
      open = true
    }
    for (const f of fib) {
      if (f.x > xTip) break
      if (on && !on(f.x)) continue
      const y = edge(f.x)
      shadow.moveTo(f.x + 0.4, y + 0.8)
      shadow.quadraticCurveTo(f.x + f.dx * 0.5 + f.bend + 0.4, y + f.len * 0.5 + 0.8, f.x + f.dx + 0.5, y + f.len + 0.9)
      const b = buckets[f.a > 0.7 ? 2 : f.a > 0.5 ? 1 : 0]
      b.moveTo(f.x, y)
      b.quadraticCurveTo(f.x + f.dx * 0.5 + f.bend, y + f.len * 0.5, f.x + f.dx, y + f.len)
    }
    ctx.lineCap = 'round'
    ctx.strokeStyle = this.fiberShadow
    ctx.lineWidth = 0.9
    ctx.stroke(shadow)
    ctx.strokeStyle = this.core
    ctx.lineWidth = 1.3
    ctx.stroke(coreP)
    ;[0.4, 0.6, 0.85].forEach((a, i) => {
      ctx.strokeStyle = this.fiber + a + ')'
      ctx.lineWidth = 0.4 + i * 0.12
      ctx.stroke(buckets[i])
    })
  }
}

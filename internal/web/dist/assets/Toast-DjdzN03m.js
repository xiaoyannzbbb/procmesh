import{d as _,w as I,q as T,j as u,v as m,N as b,y as g,T as w,r as f,o as n,e as z,f as i,E as B,t as x,u as d,z as E,h as N,c as p}from"./vue-core-Bp6Yz01l.js";import{a as L,_ as M}from"./index-D38Q1feK.js";import{X as V}from"./x-UzhAh_6M.js";import{c as l}from"./createLucideIcon-D6C9RcOc.js";import{C as X}from"./circle-alert-Bj-Z5kW_.js";/**
 * @license lucide-vue-next v0.469.0 - ISC
 *
 * This source code is licensed under the ISC license.
 * See the LICENSE file in the root directory of this source tree.
 */const q=l("CircleCheckBigIcon",[["path",{d:"M21.801 10A10 10 0 1 1 17 3.335",key:"yps3ct"}],["path",{d:"m9 11 3 3L22 4",key:"1pflzl"}]]);/**
 * @license lucide-vue-next v0.469.0 - ISC
 *
 * This source code is licensed under the ISC license.
 * See the LICENSE file in the root directory of this source tree.
 */const A=l("CircleXIcon",[["circle",{cx:"12",cy:"12",r:"10",key:"1mglay"}],["path",{d:"m15 9-6 6",key:"1uzhvr"}],["path",{d:"m9 9 6 6",key:"z0biqf"}]]);/**
 * @license lucide-vue-next v0.469.0 - ISC
 *
 * This source code is licensed under the ISC license.
 * See the LICENSE file in the root directory of this source tree.
 */const D=l("InfoIcon",[["circle",{cx:"12",cy:"12",r:"10",key:"1mglay"}],["path",{d:"M12 16v-4",key:"1dtifu"}],["path",{d:"M12 8h.01",key:"e9boi3"}]]),O={class:"toast-message"},j=["aria-label"],G="polite",P=_({__name:"Toast",props:{show:{type:Boolean},message:{},type:{},duration:{}},emits:["close"],setup(o,{emit:y}){const t=o,v=y,{t:h}=L(),a=f(!1),e=f(null),k=p(()=>{switch(t.type){case"success":return q;case"error":return A;case"warning":return X;default:return D}}),C=p(()=>{switch(t.type){case"success":return"#10b981";case"error":return"#ef4444";case"warning":return"#f59e0b";default:return"#3b82f6"}});function c(){a.value=!1,e.value&&(clearTimeout(e.value),e.value=null),setTimeout(()=>v("close"),300)}return I(()=>t.show,s=>{if(s){a.value=!0,e.value&&clearTimeout(e.value);const r=t.duration??5e3;r>0&&(e.value=setTimeout(c,r))}else a.value=!1},{immediate:!0}),T(()=>{if(t.show){a.value=!0;const s=t.duration??5e3;s>0&&(e.value=setTimeout(c,s))}}),(s,r)=>(n(),u(w,{to:"body"},[m(b,{name:"toast"},{default:g(()=>[a.value?(n(),z("div",{key:0,class:"toast-container",role:"alert","aria-live":G},[i("div",{class:E(["toast",`toast-${o.type||"info"}`])},[(n(),u(B(k.value),{size:20,color:C.value,class:"toast-icon"},null,8,["color"])),i("p",O,x(o.message),1),i("button",{type:"button",class:"toast-close","aria-label":d(h)("actions.close"),onClick:c},[m(d(V),{size:18})],8,j)],2)])):N("",!0)]),_:1})]))}}),J=M(P,[["__scopeId","data-v-4860c165"]]);export{D as I,J as T};

package api

import (
	"os/exec"
	"strings"
	"testing"
)

// Execute the actual shared script: server-render tests cannot catch cookie
// parsing and preference merging failures in browser event handlers.
func TestUIPreferenceInteractions(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is required for JavaScript interaction checks")
	}
	const checks = `
const vm = require('node:vm');
const assert = require('node:assert/strict');
const script = require('node:fs').readFileSync(0, 'utf8');
function exercise(cookie, selector, event, attrs, value) {
 const handlers = {};
 const el = {value, getAttribute:k=>attrs[k], addEventListener:(k,fn)=>handlers[k]=fn};
 const document = {cookie, querySelectorAll:s=>s===selector?[el]:[], querySelector:s=>s===selector?el:null};
 let reloads=0;
 vm.runInNewContext(script,{document,location:{pathname:'/',reload:()=>reloads++}});
 handlers[event]();
 assert.equal(reloads,1);
 return document.cookie;
}
assert.match(exercise('session=abc; zino_prefs=theme=candy|repo=obs','[data-pref]','change',{'data-pref':'ref'},'main'),/theme=candy\|repo=obs\|ref=main/);
const reset=exercise('session=abc; zino_prefs=theme=barbie|repo=obs|wrap=0|status=failed|page=4','[data-reset-prefs]','click',{},'');
assert.match(reset,/theme=barbie\|wrap=0/);
assert.doesNotMatch(reset,/repo=|status=|page=/);
`
	cmd := exec.CommandContext(t.Context(), node, "-e", checks)
	cmd.Stdin = strings.NewReader(uiScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("UI interactions: %v\n%s", err, out)
	}
}

func TestRetryBrowserInteractions(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node required for JavaScript interaction checks")
	}
	const checks = `
const vm=require('node:vm');
const assert=require('node:assert/strict');
const script=require('node:fs').readFileSync(0,'utf8');
(async()=>{
 for(const succeeds of [true,false]){
  function element(attrs={}){return {value:'',textContent:'',disabled:false,handlers:{},getAttribute:k=>attrs[k],addEventListener(k,f){this.handlers[k]=f;}};}
  const button=element({'data-retry-job':'old-job','data-retry-header':'Authorization','data-retry-prefix':'Bearer'});
  const elements={'retry-dialog':element(),'retry-form':element(),'retry-token':element(),'retry-error':element(),'retry-submit':element(),'retry-cancel':element()};
  let opened=0,closed=0,requests=0,destination='';
  elements['retry-dialog'].showModal=()=>opened++;
  elements['retry-dialog'].close=()=>{closed++;elements['retry-dialog'].handlers.close();};
  const document={querySelectorAll:()=>[],querySelector:s=>s==='[data-retry-job]'?button:null,getElementById:id=>elements[id]};
  let finish;
  const response=new Promise(resolve=>finish=resolve);
  const context={document,location:{pathname:'/jobs/old-job',assign:path=>destination=path},fetch:(path,options)=>{
   requests++;
   assert.equal(path,'/api/jobs/old-job/retry');assert.equal(options.method,'POST');
   assert.equal(options.headers.Authorization,'Bearer transient-token');
   return response;
  }};
  vm.runInNewContext(script,context);
  button.handlers.click();assert.equal(opened,1);
  elements['retry-token'].value='transient-token';
  const action=elements['retry-form'].handlers.submit({preventDefault(){}});
  assert.equal(elements['retry-token'].value,'');assert.equal(elements['retry-submit'].disabled,true);
  await elements['retry-form'].handlers.submit({preventDefault(){}});assert.equal(requests,1);
  finish({ok:succeeds,json:async()=>({id:'new-job'}),text:async()=>'<host unavailable>'});
  await action;
  assert.equal(elements['retry-submit'].disabled,false);
  if(succeeds){assert.equal(destination,'/jobs/new-job');}else{assert.equal(elements['retry-error'].textContent,'<host unavailable>');assert.equal(destination,'');}
  elements['retry-token'].value='must-clear-on-close';elements['retry-cancel'].handlers.click();
  assert.equal(elements['retry-token'].value,'');assert.equal(closed,1);
 }
})().catch(err=>{console.error(err);process.exitCode=1;});
`
	cmd := exec.CommandContext(t.Context(), node, "-e", checks)
	cmd.Stdin = strings.NewReader(uiScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("retry interactions: %v\n%s", err, out)
	}
}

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

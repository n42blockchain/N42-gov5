import json
import secrets
from eth_utils import keccak
from eth_abi import encode,decode
from chain import abi, hx, raw, sel, RPCError
from contracts import VERIFIER, APP, match_runtime, sha, word, parameters
from prover import FIELDS, prove, parts, reference

VERIFY = "verify(bytes,bytes32,bytes32)"
SUBMIT = "submitProof(bytes,bytes)"
CREATE = "createTask(bytes32,uint32)"
DIRECT = "computeDirect(bytes32,uint32)"
CREATED = hx(keccak(text="TaskCreated(uint256,address,bytes32,uint32)"))
DONE = hx(keccak(text="TaskCompleted(uint256,address,bytes32)"))


def flip(b, pos=-1):
    a = bytearray(b)
    a[pos] ^= 1
    return bytes(a)


def state(c,app):
    count, = c.query(app,"uint256","taskCount()")
    done, = c.query(app,"uint256","completedCount()")
    tasks = []
    for n in range(1,count+1):
        owner,rounds,ok,seed,result = c.query(app,"address,uint32,bool,bytes32,bytes32","tasks(uint256)",n)
        tasks.append(dict(id=n,creator=owner,rounds=rounds,done=ok,seed=seed.hex(),result=result.hex()))
    return dict(count=count,completed=done,tasks=tasks)


def reject(c,name,to,data,reason,phase,app=None):
    apps = list(dict.fromkeys([c.r["app"],app or c.r["app"]]))
    def snapshot():
        now = {a:state(c,a) for a in apps}
        key = sha(json.dumps(now,sort_keys=True).encode()).hex()
        c.r.setdefault("snapshots",{})[key] = now
        return key
    before = snapshot()
    row = c.send(name,to,data,fail=reason)
    after = snapshot()
    assert before==after
    row.update(phase=phase,before=before,after=after)


def deploy(c,build,meta):
    p = parameters()
    root = raw(p["control_root"])
    bn = raw(p["bn254_rust"])[::-1]
    obj = build[VERIFIER]
    v = c.send("deploy-verifier",None,raw(obj["init"])+root+bn)["created"].lower()
    live = raw(c.rpc("eth_getCode",v,"latest"))
    values = dict(CONTROL_ROOT_0=root[:16][::-1], CONTROL_ROOT_1=root[16:][::-1],
                  BN254_CONTROL_ID=bn,SELECTOR=raw(p["parameters"])[:4])
    match_runtime(obj,{k:b.ljust(32,b'\0') for k,b in values.items()},live)
    for key,val in values.items():
        assert c.query(v,"bytes"+str(len(val)),key+"()")== (val,)
    assert c.query(v,"string","VERSION()")==("3.1.0",)
    c.r.update(verifier=v,verifierCode=keccak(live).hex(),selector=hx(values["SELECTOR"]))
    obj = build[APP]
    image = raw(meta["image"])
    def init(addr,dep):
        return raw(obj["init"])+encode(["address","bytes32","bytes32","bytes32"],[addr,keccak(live),image,dep])
    for label in ["app","second"]:
        dep = secrets.token_bytes(32)
        assert dep!=bytes(32)
        app = c.send("deploy-"+label,None,init(v,dep))["created"].lower()
        code = raw(c.rpc("eth_getCode",app,"latest"))
        match_runtime(obj,dict(VERIFIER=raw(v).rjust(32,b'\0'),IMAGE_ID=image,deploymentId=dep),code)
        assert c.query(app,"address","VERIFIER()")== (v,)
        assert c.query(app,"bytes32","IMAGE_ID()")== (image,)
        assert c.query(app,"bytes32","deploymentId()")== (dep,)
        c.r[label]=app
        c.r[label+"Code"]=keccak(code).hex()
        c.r["deployment" if label=="app" else "secondDeployment"]=dep.hex()
    c.r["runtime_check"]="PASS"
    assert c.r["deployment"] != c.r["secondDeployment"]
    reject(c,"no-code",None,init(c.owner,dep),"BadVerifier()","configuration")
    return c.r["app"]


def create(c,app,tag,seed,n):
    rec = c.send("create-"+tag,app,abi(CREATE,seed,n))
    log, = rec["logs"]
    event,num,owner = log["topics"]
    assert event==CREATED and log["address"].lower()==app and raw(owner)[12:]==raw(c.owner)
    assert decode(["bytes32","uint32"],raw(log["data"]))==(seed,n)
    task_id = int(num,16)
    t = state(c,app)["tasks"][task_id-1]
    assert t["creator"]==c.owner and t["seed"]==seed.hex() and t["rounds"]==n
    assert not t["done"] and t["result"]==bytes(32).hex()
    return task_id


def verify_data(j,s,image):
    return abi(VERIFY,s,image,sha(j))


def formal(c,meta,tag,i):
    app = c.r["app"]
    t = state(c,app)["tasks"][i-1]
    dep, = c.query(app,"bytes32","deploymentId()")
    seed,n = raw(t["seed"]),t["rounds"]
    prefix = encode(FIELDS,[int(c.rpc("eth_chainId"),16),app,dep,i,seed,n])
    result = prove(c.tmp,tag,prefix,meta)
    journal,seal = parts(result,prefix,meta["image"])
    expected,elapsed = reference(seed,n)
    assert journal[192:]==expected
    j,claim = c.query(app,"bytes,bytes32","inspect(uint256,bytes32)",i,expected)
    assert (j,claim)==(journal,raw(result["claim"]))
    data = abi(DIRECT,seed,n)
    assert c.call(app,data)==expected
    c.send("direct-"+tag,app,data)
    root, bn = raw(meta["control_root"]),raw(meta["bn254_rust"])[::-1]
    public = [int.from_bytes(b,"little") for b in (root[:16],root[16:],claim[:16],claim[16:])]
    public.append(int.from_bytes(bn,"big"))
    # abi.encode(a,b,c,public) is 8+5 static words, G2 order unchanged.
    key = sel("verifyProof(uint256[2],uint256[2][2],uint256[2],uint256[5])")
    assert c.call(c.r["verifier"],key+seal[4:]+b"".join(map(word,public)))==word(1)
    wrong=public.copy()
    wrong[2]^=1
    assert c.call(c.r["verifier"],key+seal[4:]+b"".join(map(word,wrong)))==word(0)
    item = dict(t,tag=tag,result=expected.hex(),cpu_ms=elapsed,public=[str(x) for x in public],
                proof_bytes=len(seal)-4,seal_bytes=len(seal),journal_bytes=len(journal),
                seal_sha256=sha(seal).hex(),submit_selector=hx(sel(SUBMIT)),verify_selector=hx(sel(VERIFY)))
    del item["done"]
    for k in ("prove_ms","verify_ms","offline_ms","segments","cycles","user_cycles","receipt_bytes",
              "receipt_sha256","journal_digest","claim","check"):
        item[k]=result[k]
    c.r.setdefault("tasks",[]).append(item)
    return journal,seal


def trace(c,tx):
    try:
        obj = c.rpc("debug_traceTransaction",tx["tx"],{"disableStorage":True,"disableMemory":True})
    except RPCError as e:
        tx["trace"] = dict(status="NOT TESTED",error=e.args[0])
        return
    calls=[]
    for op in obj["structLogs"]:
        if op["op"]=="STATICCALL":
            stack = op["stack"]
            addr = int(stack[-2],16)
            calls.append([op["depth"],"0x"+format(addr,"040x"),int(stack[-4],16)])
    tx["trace"]=dict(status="FAIL",failed=obj["failed"],gas=obj["gas"],calls=calls)
    assert not obj["failed"] and obj["gas"]==tx["gas"],tx["trace"]
    assert any(a==c.r["verifier"] and d==1 for d,a,n in calls)
    assert any(int(a,16)==8 and n==768 for d,a,n in calls)
    assert {6,7,8} <= {int(a,16) for d,a,n in calls}
    assert sum(int(a,16)==2 and n==32 for d,a,n in calls)==0
    tx["trace"]["status"]="PASS"

def negative_cases(c,meta,samples):
    app,v = c.r["app"],c.r["verifier"]
    image = raw(meta["image"])
    ja,sa = samples["A"]
    jb,sb = samples["B"]
    assert state(c,app)["completed"]==0
    for n in (0,10001):
        reject(c,"rounds-"+str(n),app,abi(CREATE,sha(b"range"),n),"BadRounds()","range")
    for k,bad in [("empty",b""),("short",sa[:-1]),("tail",sa+b"\0")]:
        reject(c,"seal-"+k,app,abi(SUBMIT,ja,bad),"BadSeal()","format")
    for k,bad in [("short",ja[:-1]),("tail",ja+b"\0"),("address",flip(ja,32)),("uint32",flip(ja,160))]:
        reject(c,"journal-"+k,app,abi(SUBMIT,bad,sa),"BadJournal()","format")
    # Negate A on BN254. The point stays on curve so the pairing can return false.
    q = 21888242871839275222246405745257275088696311157297823662689037894645226208583
    broken = sa[:36]+word(q-int.from_bytes(sa[36:68],"big"))+sa[68:]
    for name,j,s,im in [("result",flip(ja),sa,image),("proof",ja,broken,image),
                        ("selector",ja,flip(sa,0),image),("mixed",jb,sa,image),
                        ("image",ja,sa,flip(image))]:
        reason = "SelectorMismatch(bytes4,bytes4)" if name=="selector" else "VerificationFailed()"
        reject(c,"verify-"+name,v,verify_data(j,s,im),reason,"crypto")
        if name!="image":
            reject(c,"submit-"+name,app,abi(SUBMIT,j,s),reason,"crypto")
    other = c.r["second"]
    reject(c,"application",other,abi(SUBMIT,ja,sa),"WrongApplication()","domain",other)

    fields = list(decode(FIELDS,ja[:192]))
    future = state(c,app)["count"]+1
    for tag,pos,val in [("deployment",2,flip(fields[2])),("future",3,future)]:
        test = fields.copy()
        test[pos] = val
        prefix = encode(FIELDS,test)
        proof = prove(c.tmp,tag,prefix,meta)
        j,s = parts(proof,prefix,meta["image"])
        c.r.setdefault("fixtures",{})[tag] = {k:proof[k] for k in (
            "claim","journal","receipt_sha256","prove_ms","verify_ms","cycles","segments")}
        c.send("valid-"+tag,v,verify_data(j,s,image))
        payload = abi(SUBMIT,j,s)
        if tag=="deployment":
            reject(c,"deployment",app,payload,"WrongDeployment()","domain")
        else:
            reject(c,"missing",app,payload,"MissingTask()","task")
            assert create(c,app,"mismatch",flip(fields[4]),fields[5]) == future
            reject(c,"mismatch",app,payload,"InputMismatch()","task")
    assert state(c,app)["completed"]==0


def complete(c,meta,samples):
    app,v = c.r["app"],c.r["verifier"]
    image = raw(meta["image"])
    for k,task in enumerate(c.r["tasks"]):
        tag = task["tag"]
        j,s = samples[tag]
        verify = c.send("verify-"+tag,v,verify_data(j,s,image))
        assert not verify["logs"]
        pre = state(c,app)
        assert pre["completed"]==k and not pre["tasks"][task["id"]-1]["done"]
        tx = c.send("submit-"+tag,app,abi(SUBMIT,j,s),signer=c.relayer if k==0 else c.account)
        post = state(c,app)
        log, = tx["logs"]
        sig,num,owner = log["topics"]
        assert sig==DONE and int(num,16)==task["id"] and raw(owner)[12:]==raw(c.owner)
        assert log["address"].lower()==app and raw(log["data"])==raw(task["result"])
        t = pre["tasks"][task["id"]-1]
        t.update(done=True,result=task["result"])
        pre["completed"]+=1
        assert pre==post and t["creator"]==c.owner
        if k==0:
            assert tx["sender"]!=c.owner
            trace(c,tx)
        by_name = {x["name"]:x for x in c.txs}
        task["gas"] = {name:by_name[name+"-"+tag]["gas"] for name in ("create","direct","verify","submit")}
        task["gas"]["business"] = task["gas"]["create"]+task["gas"]["submit"]
    ja,sa = samples["A"]
    reject(c,"duplicate",app,abi(SUBMIT,ja,sa),"AlreadyDone()","replay")
    final = state(c,app)
    assert final["completed"]==len(samples)
    assert not final["tasks"][-1]["done"]
    c.check_isolation()
    c.stop()
    c.start()
    assert final == state(c,app)
    assert c.query(app,"bytes32","deploymentId()")== (raw(c.r["deployment"]),)
    for k in ("app","verifier"):
        assert keccak(raw(c.rpc("eth_getCode",c.r[k],"latest"))).hex()==c.r[k+"Code"]
    # Re-read the canonical transactions and receipts, independent of the log index.
    expected = sorted(t["id"] for t in c.r["tasks"])
    def ids(logs):
        return sorted(int(l["topics"][1],16) for l in (logs or [])
                      if l["address"].lower()==app and l["topics"][0]==DONE)
    last=c.txs[-1]["block"]
    mined=[]
    for height in range(1,last+1):
        mined.extend(c.rpc("eth_getBlockByNumber",hex(height),False)["transactions"])
    assert mined==[x["tx"] for x in c.txs]
    persisted=[]
    for tx in c.txs:
        receipt=c.rpc("eth_getTransactionReceipt",tx["tx"])
        assert receipt and int(receipt["status"],16)==tx["status"]
        assert int(receipt["gasUsed"],16)==tx["gas"]
        def content(logs):
            return [(l["address"],l["topics"],l["data"]) for l in logs or []]
        assert content(receipt["logs"])==content(tx["logs"])
        persisted.extend(receipt["logs"] or [])
    assert ids(persisted)==expected
    c.r.update(restart="PASS",final=final,completion_events=len(expected),
               persisted_receipts=len(mined))
    # Compare range queries separately with the canonical receipt set.
    checks=c.r["log_queries"]={}
    for key,query in (
        ("filtered_latest",dict(address=app,fromBlock="0x0",toBlock="latest",topics=[DONE])),
        ("filtered_height",dict(address=app,fromBlock="0x1",toBlock=hex(last),topics=[DONE])),
        ("range",dict(fromBlock="0x1",toBlock=hex(last)))):
        try:
            found=ids(c.rpc("eth_getLogs",query))
            checks[key]=dict(status="PASS" if found==expected else "FAIL",ids=found)
        except RPCError as e:
            checks[key]=dict(status="FAIL",error=e.args[0])
    print("persisted receipts",len(mined),"events",ids(persisted),"log queries",checks,flush=True)

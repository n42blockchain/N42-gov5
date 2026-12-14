import json
import socket
import subprocess
import time
import urllib.request

from eth_account import Account
from eth_abi import encode, decode
from eth_utils import keccak, to_checksum_address
from contracts import BUILD, N42_ROOT, sha

LIMIT = 15_000_000
LOCAL = "127.0.0.1"
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def hx(b):
    return "0x"+b.hex()


def raw(x):
    return bytes.fromhex(x.removeprefix("0x"))


def sel(signature):
    return keccak(text=signature)[:4]


def abi(signature, *args):
    fields = signature.split("(")[1][:-1]
    return sel(signature) + (encode(fields.split(","), args) if fields else b"")


def port(kind=socket.SOCK_STREAM):
    with socket.socket(type=kind) as sock:
        sock.bind((LOCAL, 0))
        return sock.getsockname()[1]


class RPCError(Exception):
    pass


class Chain:
    def __init__(self, tmp, report):
        self.tmp, self.r = tmp, report
        self.db = tmp / "db"
        self.account, self.relayer = Account.create(), Account.create()
        self.owner = self.account.address.lower()
        self.node = None
        self.txs = report.setdefault("transactions", [])

    def rpc(self, method, *args):
        data = json.dumps(dict(jsonrpc="2.0", id=1, method=method, params=args)).encode()
        req = urllib.request.Request(self.url, data, {"Content-Type":"application/json"})
        with opener.open(req, timeout=45) as response:
            obj = json.load(response)
        if "error" in obj:
            raise RPCError(obj["error"])
        return obj["result"]

    def start(self):
        p = port()
        self.url = f"http://{LOCAL}:{p}"
        cmd = [str(BUILD/"n42"), "--ethdev", "--mine", "--etherbase", self.owner,
               "--data.dir", str(self.db), "--http", "--http.addr", LOCAL,
               "--http.api", "eth,net,web3,debug", "--http.port", str(p),
               "--p2p.no-discovery", "--p2p.local-ip", LOCAL, "--p2p.allowlist", "127.0.0.0/8",
               "--p2p.listen", f"/ip4/{LOCAL}/tcp/{port()}", "--p2p.max-peers", "0",
               "--p2p.tcp-port", str(port()), "--p2p.udp-port", str(port(socket.SOCK_DGRAM))]
        with open(self.tmp/"node.log", "ab") as log:
            self.node = subprocess.Popen(cmd, cwd=self.tmp, stdout=log, stderr=subprocess.STDOUT)
        self.r.setdefault("processes", []).append(dict(node_pid=self.node.pid, rpc=p, args=cmd[1:]))
        for _ in range(160):
            if self.node.poll() is not None:
                raise RuntimeError("node exited")
            try:
                chain_id = self.rpc("eth_chainId")
                break
            except (OSError, RPCError):
                time.sleep(.25)
        else:
            raise TimeoutError("RPC")
        assert int(chain_id, 16) == 1337
        g = self.rpc("eth_getBlockByNumber","0x0",False)
        assert int(g["gasLimit"],16) == 1_000_000_000
        if "genesis" in self.r:
            assert g["hash"] == self.r["genesis"]
        else:
            initial = self.balance(self.owner)
            assert initial >= 10**26 and self.nonce(self.owner)==0
            self.r.update(genesis=g["hash"], chain=1337, gasLimit=int(g["gasLimit"],16),
                          creator=self.owner, relayer=self.relayer.address.lower(), initial=initial)
        time.sleep(.6)
        self.check_isolation()
        print("chain", chain_id, g["hash"], p, flush=True)

    def check_isolation(self):
        rows = subprocess.check_output(["ss","-H","-ltnup"],text=True).splitlines()
        bound = [r.split()[4] for r in rows if "pid="+str(self.node.pid)+"," in r]
        assert bound and all(x.startswith("127.0.0.1:") for x in bound), bound
        assert int(self.rpc("net_peerCount"),16)==0
        self.r["processes"][-1].update(listeners=bound,peers=0)

    def stop(self):
        if self.node and self.node.poll() is None:
            self.node.terminate()
            try:
                self.node.wait(timeout=25)
            except subprocess.TimeoutExpired:
                self.node.kill()
                self.node.wait()
                raise
        self.node = None

    def balance(self, addr):
        return int(self.rpc("eth_getBalance",addr,"latest"),16)

    def nonce(self, addr):
        return int(self.rpc("eth_getTransactionCount",addr,"latest"),16)

    def call(self, to, data, sender=None, at="latest"):
        req = dict(data=hx(data), gas=hex(LIMIT), gasPrice=hex(2_000_000_000),
                   **{"from":sender or self.owner})
        if to:
            req["to"] = to
        return raw(self.rpc("eth_call",req,at))

    def query(self, to, types, signature, *args):
        return decode(types.split(","),self.call(to, abi(signature,*args)))

    def vectors(self):
        rows = self.r["vectors"] = {}
        def test(label,n,data,expected):
            try:
                got = self.call("0x"+f"{n:040x}", data)
            except RPCError as e:
                assert expected is None and "bn256" in e.args[0]["message"], e
                rows[label] = dict(status="PASS", error=e.args[0],input_sha=sha(data).hex())
                return
            assert expected is not None and got == expected, (label,got)
            rows[label] = dict(status="PASS", output=hx(got), size=len(got), input_sha=sha(data).hex())
        test("sha256-abc",2,b"abc",sha(b"abc"))
        for n,name in enumerate(["bn256Add","bn256ScalarMul","bn256Pairing"],6):
            cases = json.loads((N42_ROOT/f"internal/vm/testdata/precompiles/{name}.json").read_text())
            c = cases[0]
            test(name+"-"+c["Name"],n,raw(c["Input"]),raw(c["Expected"]))
            if n == 8:
                # The first pair of jeff1 consists of two nonzero points.
                test("pairing-false",8,raw(c["Input"])[:192],bytes(32))
            test(name+"-invalid",n,b"\xff"*(192 if n==8 else 128),None)
        print("vectors",len(rows),flush=True)

    def send(self, name, to, data=b"", signer=None, value=0, fail=None):
        signer = signer or self.account
        sender = signer.address.lower()
        nonce = self.nonce(sender)
        start_balance = self.balance(sender)
        assert start_balance >= LIMIT*2_000_000_000 + value
        tx = dict(nonce=nonce,gas=LIMIT,gasPrice=2_000_000_000,chainId=1337,value=value,data=data)
        if to:
            tx["to"] = to_checksum_address(to)
        signed = signer.sign_transaction(tx)
        assert Account.recover_transaction(signed.raw_transaction).lower() == sender
        t0 = time.monotonic()
        h = self.rpc("eth_sendRawTransaction",hx(signed.raw_transaction))
        while time.monotonic()-t0 < 75:
            receipt = self.rpc("eth_getTransactionReceipt",h)
            if receipt and receipt.get("blockNumber"):
                break
            time.sleep(.12)
        else:
            raise TimeoutError(name,h)
        ms = round(1000*(time.monotonic()-t0),3)
        height = int(receipt["blockNumber"],16)
        block = self.rpc("eth_getBlockByNumber",hex(height),False)
        gas = int(receipt["gasUsed"],16)
        status = int(receipt["status"],16)
        assert h == receipt["transactionHash"] and h in block["transactions"], (h,block["transactions"])
        assert gas < LIMIT and status == int(not fail), (name,gas,status)
        assert self.nonce(sender)==nonce+1
        item = dict(name=name,tx=h,signed_hash=hx(signed.hash),block=height,blockHash=receipt["blockHash"],rpcBlock=block["hash"],
                    sender=sender,nonce=nonce,gas=gas,limit=LIMIT,status=status,wait_ms=ms,
                    calldata=len(data),nonzero=len(data)-data.count(0),input_sha=sha(data).hex(),
                    to=to,logs=receipt.get("logs") or [],created=receipt.get("contractAddress"))
        item["selector"]=hx(data[:4]) if to and data else None
        item["tx_index"]=int(receipt["transactionIndex"],16)
        item["gas_price"]=tx["gasPrice"]
        item["balance_before"]=start_balance
        item["balance_after"]=self.balance(sender)
        self.txs.append(item)
        print(name,height,h,status,gas,flush=True)
        if fail:
            assert not item["logs"]
            item["expected"] = fail
            try:
                self.call(to,data,sender,hex(height-1))
            except RPCError as exc:
                err = exc.args[0]
                item["revert"] = err
                assert err.get("code")==3 and err.get("data","").lower().startswith(hx(sel(fail))), (name,err,hx(sel(fail)))
            else:
                raise AssertionError("expected revert")
        item["check"]="PASS"
        return item

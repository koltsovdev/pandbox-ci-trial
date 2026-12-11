// MongoDB buildInfo over the wire protocol, run inside a sandbox, where the
// workspace has Node and MONGO_URL but no MongoDB client. Exit 0 only after a
// complete reply with the version given as the last argument.
process.exitCode=1;
const net=require("net"),u=new URL(process.env.MONGO_URL),want=process.argv[process.argv.length-1];
const i32=n=>{const b=Buffer.alloc(4);b.writeInt32LE(n);return b};
const cstr=s=>Buffer.from(s+"\0"),str=s=>{const b=cstr(s);return Buffer.concat([i32(b.length),b])};
const el=(t,k,v)=>Buffer.concat([Buffer.from([t]),cstr(k),v]);
const body=Buffer.concat([el(0x10,"buildInfo",i32(1)),el(0x02,"$db",str("admin")),Buffer.from([0])]);
const doc=Buffer.concat([i32(body.length+4),body]);
const msg=Buffer.concat([i32(21+doc.length),i32(1),i32(0),i32(2013),i32(0),Buffer.from([0]),doc]);
let reply=Buffer.alloc(0);
const socket=net.connect(Number(u.port)||27017,u.hostname,()=>socket.write(msg));
socket.setTimeout(10000,()=>{console.error("timeout");socket.destroy();process.exitCode=2});
socket.on("error",e=>{console.error(e.code||e.message);process.exitCode=2});
socket.on("data",d=>{reply=Buffer.concat([reply,d]);if(reply.length>=4&&reply.length>=reply.readInt32LE(0)){socket.end();
 const m=/\x02version\0[\s\S]{4}([^\0]*)\0/.exec(reply.toString("latin1"));const v=m&&m[1];
 console.log(JSON.stringify({mongodb_version:v}));process.exitCode=v===want?0:1}});

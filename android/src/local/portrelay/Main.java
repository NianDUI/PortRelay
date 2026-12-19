package local.portrelay;
import android.app.*;
import android.os.*;
import android.content.*;
import android.content.res.Configuration;
import android.content.pm.PackageManager;
import android.webkit.*;
import android.widget.*;
import android.view.*;
import org.json.JSONObject;
import java.net.*;
import java.io.*;
public class Main extends Activity {
 static final String URL="http://127.0.0.1:16380/";
 WebView web;
 boolean shown;
 String scanned;
 protected void onCreate(Bundle b){
  super.onCreate(b);
  TextView loading=new TextView(this);loading.setGravity(Gravity.CENTER);loading.setText("PortRelay 正在启动…");setContentView(loading);
  loading.setCompoundDrawablesWithIntrinsicBounds(null,getDrawable(R.mipmap.ic_launcher),null,null);
  loading.setCompoundDrawablePadding(24);
  startForegroundService(new Intent(this,Relay.class));
  new Thread(()->{
   for(int i=0;i<55;i++){
    SystemClock.sleep(170);
    if(isFinishing()||isDestroyed())return;
    if(Relay.failure!=null)break;
    if(Relay.core==null||!Relay.core.isAlive())continue;
    try{
     HttpURLConnection c=(HttpURLConnection)new URL(URL+"api/menu").openConnection();
     c.setConnectTimeout(350);c.setReadTimeout(500);
     String line;
     try(BufferedReader r=new BufferedReader(new InputStreamReader(c.getInputStream()))){line=r.readLine();}
     if(new JSONObject(line).getInt("pid")>0){runOnUiThread(this::display);return;}
    }catch(Exception ignored){}
   }
   runOnUiThread(()->loading.setText("PortRelay 无法启动，请检查本地端口。\n"+Relay.failure));
  }).start();
 }
 void display(){
  if(isFinishing()||isDestroyed())return;
  web=new WebView(this);web.getSettings().setJavaScriptEnabled(true);
  web.getSettings().setAllowFileAccess(false);web.getSettings().setAllowContentAccess(false);
  web.setWebChromeClient(new WebChromeClient());
  web.setWebViewClient(new WebViewClient(){
   public boolean shouldOverrideUrlLoading(WebView v,WebResourceRequest req){
    String url=req.getUrl().toString();
    if(url.equals("portrelay://install")&&req.isForMainFrame()&&req.hasGesture())installUpdate();
    if(req.isForMainFrame()&&req.hasGesture()){
     if(url.equals("portrelay://lan-on"))requestLan();
     if(url.equals("portrelay://lan-off"))startService(new Intent(Main.this,LanVPN.class).setAction(LanVPN.DISCONNECT));
    }
    if(url.equals("portrelay://scan"))scan();
    return !url.startsWith(URL);
   }
   public void onPageFinished(WebView v,String u){applyTheme();visibility(shown);}
  });
  FrameLayout frame=new FrameLayout(this);
  frame.addView(web);
  setContentView(frame);
  if(Build.VERSION.SDK_INT>=35)frame.setOnApplyWindowInsetsListener((v,insets)->{
   android.graphics.Insets pad=insets.getInsets(WindowInsets.Type.systemBars()|WindowInsets.Type.displayCutout()|WindowInsets.Type.ime());v.setPadding(pad.left,pad.top,pad.right,pad.bottom);return insets;
  });
  applyTheme();
  web.loadUrl(URL+"?android&lanVPN=1&theme="+(isNight()?"dark":"light")+(new File(getFilesDir(),"sync-local.json").exists()?"#all":"#devices"));
 }
 boolean isNight(){
  return (getResources().getConfiguration().uiMode&Configuration.UI_MODE_NIGHT_MASK)==Configuration.UI_MODE_NIGHT_YES;
 }
 void applyTheme(){
  boolean dark=isNight();
  int surface=dark?0xff12141a:0xfff2f4f9;
  Window w=getWindow();
  w.setStatusBarColor(surface);w.setNavigationBarColor(surface);
  View decor=w.getDecorView();
  decor.setBackgroundColor(surface);
  int mask=View.SYSTEM_UI_FLAG_LIGHT_STATUS_BAR|View.SYSTEM_UI_FLAG_LIGHT_NAVIGATION_BAR;
  decor.setSystemUiVisibility((decor.getSystemUiVisibility()&~mask)|(dark?0:mask));
  if(web!=null){
   web.setBackgroundColor(surface);
   web.evaluateJavascript("window.portRelayTheme&&window.portRelayTheme("+dark+")",null);
  }
 }
 public void onConfigurationChanged(Configuration c){super.onConfigurationChanged(c);applyTheme();}
 public void onBackPressed(){
  if(web==null){super.onBackPressed();return;}
  web.evaluateJavascript("Boolean(window.portRelayBack && window.portRelayBack())",r->{
   if(!"true".equals(r))moveTaskToBack(true);
  });
 }
 void requestLan(){
  if(LanVPN.occupied(this)){
   Toast.makeText(this,"已有系统 VPN，PortRelay 不会接管。可继续使用本机端口。",Toast.LENGTH_LONG).show();
   return;
  }
  new AlertDialog.Builder(this).setTitle("连接系统虚拟网卡？")
   .setMessage("Android 只能同时运行一个 VPN。其他应用将可通过已授权的虚拟 IP 和端口访问共享服务。断开或授权变更后需手动重连。")
   .setNegativeButton("取消",null).setPositiveButton("继续",(dialog,which)->{
    if(LanVPN.occupied(this)){Toast.makeText(this,"已有系统 VPN，取消连接",Toast.LENGTH_LONG).show();return;}
    Intent auth=android.net.VpnService.prepare(this);
    if(auth==null)startForegroundService(new Intent(this,LanVPN.class));
    else startActivityForResult(auth,22);
   }).show();
 }
 void installUpdate(){
  try{
   PackageManager pm=getPackageManager();
   android.content.pm.PackageInfo next=pm.getPackageArchiveInfo(UpdateProvider.apk(this).getPath(),PackageManager.GET_SIGNATURES);
   android.content.pm.PackageInfo current=pm.getPackageInfo(getPackageName(),PackageManager.GET_SIGNATURES);
   if(next==null||!getPackageName().equals(next.packageName)||next.versionCode<=current.versionCode||
     current.signatures==null||!java.util.Arrays.equals(current.signatures,next.signatures)){
    Toast.makeText(this,"安装包版本或签名无效",Toast.LENGTH_LONG).show();return;
   }
   if(!pm.canRequestPackageInstalls()){
    Toast.makeText(this,"授权后请返回并再次点击安装",Toast.LENGTH_LONG).show();
    startActivity(new Intent(android.provider.Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES,android.net.Uri.parse("package:"+getPackageName())));return;
   }
   startActivity(new Intent(Intent.ACTION_VIEW).setDataAndType(UpdateProvider.URI,UpdateProvider.MIME).addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION));
  }catch(Exception e){Toast.makeText(this,"无法打开系统安装器",Toast.LENGTH_LONG).show();}
 }
 void scan(){
  if(checkSelfPermission(android.Manifest.permission.CAMERA)!=PackageManager.PERMISSION_GRANTED){requestPermissions(new String[]{android.Manifest.permission.CAMERA},20);return;}
  startActivityForResult(new Intent(this,Scan.class),21);
 }
 public void onRequestPermissionsResult(int id,String[] p,int[] results){
  super.onRequestPermissionsResult(id,p,results);
  if(id==20&&results.length>0&&results[0]==PackageManager.PERMISSION_GRANTED)scan();
 }
 protected void onActivityResult(int req,int code,Intent data){
  super.onActivityResult(req,code,data);
  if(req==22&&code==RESULT_OK)startForegroundService(new Intent(this,LanVPN.class));
  if(req==21&&code==RESULT_OK&&data!=null)scanned=data.getStringExtra("code");
 }
 void visibility(boolean on){
  if(web==null)return;
  String cmd="window.setRelayVisible&&window.setRelayVisible("+on+");fetch('/api/sync',{method:'POST',headers:{'Content-Type':'application/json','X-PortRelay':'save'},body:JSON.stringify({Action:'"+(on?"resume":"pause")+"'})})";
  web.evaluateJavascript(cmd,null);
  if(on&&scanned!=null){web.evaluateJavascript("window.receivePairCode("+JSONObject.quote(scanned)+")",null);scanned=null;}
 }
 protected void onResume(){super.onResume();shown=true;if(web!=null)web.onResume();visibility(true);}
 protected void onPause(){shown=false;visibility(false);if(web!=null)web.onPause();super.onPause();}
 protected void onDestroy(){if(web!=null)web.destroy();super.onDestroy();}
}

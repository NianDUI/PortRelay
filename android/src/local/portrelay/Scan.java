package local.portrelay;
import android.app.Activity;
import android.content.Intent;
import android.hardware.Camera;
import android.os.Bundle;
import android.view.*;
import android.widget.Toast;
import com.google.zxing.*;
import com.google.zxing.common.HybridBinarizer;
import com.google.zxing.qrcode.QRCodeReader;
import java.util.*;
import java.util.concurrent.*;

@SuppressWarnings("deprecation")
public class Scan extends Activity implements SurfaceHolder.Callback{
 Camera camera;
 boolean busy;
 final ExecutorService worker=Executors.newSingleThreadExecutor();
 public void onCreate(Bundle b){
  super.onCreate(b);
  SurfaceView view=new SurfaceView(this);setContentView(view);view.getHolder().addCallback(this);
  Toast.makeText(this,"请将电脑上的配对二维码完整放入取景框",Toast.LENGTH_LONG).show();
 }
 public void surfaceCreated(SurfaceHolder holder){
  try{
   camera=Camera.open();
   Camera.Parameters p=camera.getParameters();
   Camera.Size best=Collections.min(p.getSupportedPreviewSizes(),Comparator.comparingInt(s->Math.abs(s.width-1280)+Math.abs(s.height-720)));
   p.setPreviewSize(best.width,best.height);
   if(p.getSupportedFocusModes().contains(Camera.Parameters.FOCUS_MODE_CONTINUOUS_PICTURE))p.setFocusMode(Camera.Parameters.FOCUS_MODE_CONTINUOUS_PICTURE);
   camera.setParameters(p);camera.setDisplayOrientation(90);camera.setPreviewDisplay(holder);
   camera.setPreviewCallback((bytes,cam)->{
    if(busy||bytes==null)return;
    busy=true;
    byte[] frame=Arrays.copyOf(bytes,best.width*best.height);
    worker.execute(()->{
     try{
      LuminanceSource lum=new PlanarYUVLuminanceSource(frame,best.width,best.height,0,0,best.width,best.height,false);
      String text=new QRCodeReader().decode(new BinaryBitmap(new HybridBinarizer(lum)),Collections.singletonMap(DecodeHintType.TRY_HARDER,true)).getText();
      if(text.startsWith("PR1.")&&text.length()<8192){
       runOnUiThread(()->{setResult(RESULT_OK,new Intent().putExtra("code",text));finish();});return;
      }
     }catch(Exception ignored){}
     runOnUiThread(()->busy=false);
    });
   });camera.startPreview();
  }catch(Exception ex){Toast.makeText(this,"相机不可用，可以粘贴配对码",Toast.LENGTH_LONG).show();finish();}
 }
 public void surfaceChanged(SurfaceHolder h,int f,int w,int ht){}
 public void surfaceDestroyed(SurfaceHolder h){if(camera!=null){camera.setPreviewCallback(null);camera.release();camera=null;}}
 protected void onDestroy(){worker.shutdownNow();super.onDestroy();}
}

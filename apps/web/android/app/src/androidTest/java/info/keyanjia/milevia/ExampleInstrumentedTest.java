package info.keyanjia.milevia;

import static org.junit.Assert.*;

import android.content.Context;
import androidx.test.ext.junit.runners.AndroidJUnit4;
import androidx.test.platform.app.InstrumentationRegistry;
import org.junit.Test;
import org.junit.runner.RunWith;

/**
 * Instrumented test, which will execute on an Android device.
 *
 * @see <a href="http://d.android.com/tools/testing">Testing documentation</a>
 */
@RunWith(AndroidJUnit4.class)
public class ExampleInstrumentedTest {

    @Test
    public void useAppContext() throws Exception {
        // 被测应用的上下文
        Context appContext = InstrumentationRegistry.getInstrumentation().getTargetContext();

        // 断言被测应用的包名，须与 app/build.gradle 中的 applicationId 保持一致；
        // 若后续修改 applicationId，请同步更新此处，避免误报失败。
        assertEquals("info.keyanjia.milevia", appContext.getPackageName());
    }
}

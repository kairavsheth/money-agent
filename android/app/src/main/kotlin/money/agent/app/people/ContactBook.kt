package money.agent.app.people

import android.Manifest
import android.content.Context
import android.content.pm.PackageManager
import android.provider.ContactsContract
import androidx.core.content.ContextCompat
import money.agent.core.api.ApiClient
import money.agent.core.api.ContactIn
import money.agent.core.people.Phones

/**
 * The phone's contacts, read with the member's permission: every contact with a phone number, its
 * name and nicknames. Only the hash of each number leaves the phone ([Phones.sha256]).
 */
object ContactBook {
    data class Person(val name: String, val nicknames: List<String>, val numbers: List<String>)

    fun permitted(context: Context): Boolean =
        ContextCompat.checkSelfPermission(context, Manifest.permission.READ_CONTACTS) == PackageManager.PERMISSION_GRANTED

    /** Everyone with a phone number, by contact. */
    fun read(context: Context): List<Person> {
        if (!permitted(context)) return emptyList()
        val names = HashMap<Long, String>()
        val numbers = HashMap<Long, MutableList<String>>()
        val nicks = HashMap<Long, MutableList<String>>()
        val cr = context.contentResolver
        cr.query(
            ContactsContract.CommonDataKinds.Phone.CONTENT_URI,
            arrayOf(ContactsContract.CommonDataKinds.Phone.CONTACT_ID, ContactsContract.CommonDataKinds.Phone.DISPLAY_NAME, ContactsContract.CommonDataKinds.Phone.NUMBER),
            null, null, null,
        )?.use { c ->
            while (c.moveToNext()) {
                val id = c.getLong(0)
                val name = c.getString(1)?.trim().orEmpty()
                val number = c.getString(2)?.trim().orEmpty()
                if (name.isEmpty() || number.isEmpty()) continue
                names[id] = name
                numbers.getOrPut(id) { mutableListOf() }.add(number)
            }
        }
        cr.query(
            ContactsContract.Data.CONTENT_URI,
            arrayOf(ContactsContract.Data.CONTACT_ID, ContactsContract.CommonDataKinds.Nickname.NAME),
            "${ContactsContract.Data.MIMETYPE} = ?",
            arrayOf(ContactsContract.CommonDataKinds.Nickname.CONTENT_ITEM_TYPE),
            null,
        )?.use { c ->
            while (c.moveToNext()) {
                val n = c.getString(1)?.trim().orEmpty()
                if (n.isNotEmpty()) nicks.getOrPut(c.getLong(0)) { mutableListOf() }.add(n)
            }
        }
        return names.map { (id, name) -> Person(name, nicks[id].orEmpty().distinct(), numbers[id].orEmpty()) }
    }

    /** People whose name, a word of it, or a nickname starts with [q] (nicknames find the real name). */
    fun search(people: List<Person>, q: String, limit: Int = 8): List<Person> {
        val s = q.trim().lowercase()
        if (s.isEmpty()) return emptyList()
        return people.filter { p ->
            p.name.lowercase().startsWith(s) || p.name.lowercase().split(' ').any { it.startsWith(s) } ||
                p.nicknames.any { it.lowercase().startsWith(s) }
        }.sortedBy { it.name.lowercase() }.take(limit)
    }

    /** Sends every contact (name, nicknames, number hashes) to the server, 500 at a time. */
    fun import(context: Context, api: ApiClient): Int {
        val list = read(context).flatMap { p ->
            p.numbers.mapNotNull { Phones.sha256(it) }.distinct().map { h -> ContactIn(p.name.take(200), h, nicknames = p.nicknames.take(10)) }
        }.distinctBy { it.phoneSha256 }
        list.chunked(500).forEach { api.postContacts(it) }
        return list.size
    }
}
